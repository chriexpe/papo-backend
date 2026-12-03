package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"papo/internal/models"
)

// --- exibição de roles: show_members_separately e position ---

// roleDisplayMigration é a migration que adiciona position e
// show_members_separately às roles.
const roleDisplayMigration = "022_role_display.sql"

// applyMigrationFile aplica a seção Up de uma migration do projeto.
func applyMigrationFile(db *sql.DB, name string) error {
	content, err := os.ReadFile(filepath.Join(migrationsDir, name))
	if err != nil {
		return err
	}
	if _, err := db.Exec(gooseUpSection(string(content))); err != nil {
		return fmt.Errorf("falha ao aplicar migration %s: %w", name, err)
	}
	return nil
}

// applyMigrationsBefore aplica, em ordem, as migrations anteriores a name.
func applyMigrationsBefore(db *sql.DB, name string) error {
	files, err := filepath.Glob(filepath.Join(migrationsDir, "*.sql"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, file := range files {
		if filepath.Base(file) >= name {
			break
		}
		if err := applyMigrationFile(db, filepath.Base(file)); err != nil {
			return err
		}
	}
	return nil
}

// openSchemaBefore cria um banco temporário só deste teste com o schema de
// antes de migration, sem tocar no banco compartilhado do pacote.
func openSchemaBefore(t *testing.T, migration string) *sql.DB {
	t.Helper()
	baseURL := testDatabaseURL()
	baseDB, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatalf("falha ao abrir conexão base: %v", err)
	}
	t.Cleanup(func() { baseDB.Close() })

	name, err := createTempDatabase(baseDB)
	if err != nil {
		t.Fatalf("falha ao criar banco temporário: %v", err)
	}
	t.Cleanup(func() { dropTempDatabase(baseDB, name) })

	url, err := withDatabase(baseURL, name)
	if err != nil {
		t.Fatalf("falha ao montar DSN: %v", err)
	}
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("falha ao abrir banco temporário: %v", err)
	}
	// Fecha antes do DROP DATABASE (Cleanup roda em ordem inversa).
	t.Cleanup(func() { db.Close() })

	if err := applyMigrationsBefore(db, migration); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestRoleDisplayMigrationKeepsExistingRoles garante que a migration numera
// as roles existentes na ordem em que as listas já as devolviam
// (created_at, id), deixa todas fora da lista separada e não mexe nas
// permissões, atribuições e permissões de canal.
func TestRoleDisplayMigrationKeepsExistingRoles(t *testing.T) {
	db := openSchemaBefore(t, roleDisplayMigration)
	ctx := testCtx()

	older := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Hour)
	// Ids fixos para o desempate por id ser conhecido: "b..." e "c..."
	// têm o mesmo created_at; a última não tem created_at (NULL vem por
	// último em ORDER BY created_at).
	seed := []struct {
		id        string
		createdAt any
	}{
		{"c0000000-0000-4000-8000-000000000000", newer},
		{"d0000000-0000-4000-8000-000000000000", nil},
		{"b0000000-0000-4000-8000-000000000000", newer},
		{"a0000000-0000-4000-8000-000000000000", older},
	}
	for i, role := range seed {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO roles (id, name, color, permissions, created_at)
			 VALUES ($1, $2, '#123456', '{"manage_roles": true}', $3)`,
			role.id, fmt.Sprintf("legacy_%d", i), role.createdAt,
		); err != nil {
			t.Fatalf("falha ao inserir role legada: %v", err)
		}
	}
	var userID string
	if err := db.QueryRowContext(ctx,
		`INSERT INTO users (username, password_hash) VALUES ('legacy_user', 'hash') RETURNING id`,
	).Scan(&userID); err != nil {
		t.Fatalf("falha ao inserir usuário legado: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		"INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)",
		userID, seed[0].id,
	); err != nil {
		t.Fatalf("falha ao atribuir role legada: %v", err)
	}
	channelPermissions := fmt.Sprintf(`{"%s": {"read_channel": true}}`, seed[0].id)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO channels (name, type, position, permissions) VALUES ('legacy', 'text', 1, $1)`,
		channelPermissions,
	); err != nil {
		t.Fatalf("falha ao inserir canal legado: %v", err)
	}

	if err := applyMigrationFile(db, roleDisplayMigration); err != nil {
		t.Fatal(err)
	}

	rows, err := db.QueryContext(ctx,
		"SELECT id, position, show_members_separately, permissions->>'manage_roles' FROM roles ORDER BY position",
	)
	if err != nil {
		t.Fatalf("falha ao listar roles migradas: %v", err)
	}
	defer rows.Close()
	wantOrder := []string{seed[3].id, seed[2].id, seed[0].id, seed[1].id}
	var got []string
	for rows.Next() {
		var id, manageRoles string
		var position int
		var separate bool
		if err := rows.Scan(&id, &position, &separate, &manageRoles); err != nil {
			t.Fatalf("falha ao ler role migrada: %v", err)
		}
		if position != len(got)+1 {
			t.Errorf("role %s: esperava position %d, obtive %d", id, len(got)+1, position)
		}
		if separate {
			t.Errorf("role %s: esperava show_members_separately false", id)
		}
		if manageRoles != "true" {
			t.Errorf("role %s: permissões alteradas pela migration", id)
		}
		got = append(got, id)
	}
	if fmt.Sprint(got) != fmt.Sprint(wantOrder) {
		t.Errorf("esperava a ordem %v, obtive %v", wantOrder, got)
	}

	var assigned int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM user_roles WHERE user_id = $1 AND role_id = $2", userID, seed[0].id,
	).Scan(&assigned); err != nil || assigned != 1 {
		t.Errorf("atribuição perdida na migration (count=%d, err=%v)", assigned, err)
	}
	var permissions string
	if err := db.QueryRowContext(ctx,
		"SELECT permissions::text FROM channels WHERE name = 'legacy'",
	).Scan(&permissions); err != nil {
		t.Fatalf("falha ao ler canal legado: %v", err)
	}
	var stillThere bool
	if err := db.QueryRowContext(ctx,
		"SELECT permissions ? $1 FROM channels WHERE name = 'legacy'", seed[0].id,
	).Scan(&stillThere); err != nil || !stillThere {
		t.Errorf("permissão de canal perdida na migration: %s", permissions)
	}

	// A constraint barra posições repetidas no commit.
	if _, err := db.ExecContext(ctx,
		"UPDATE roles SET position = 1 WHERE id = $1", seed[0].id,
	); err == nil {
		t.Error("esperava erro ao repetir uma posição")
	}
}

// rolePositions lista os ids das roles na ordem de exibição e falha se as
// posições não forem exatamente 1..n.
func rolePositions(t *testing.T) []string {
	t.Helper()
	roles, err := ListRoles(testCtx())
	if err != nil {
		t.Fatalf("ListRoles retornou erro: %v", err)
	}
	ids := make([]string, 0, len(roles))
	for i, role := range roles {
		if role.Position != i+1 {
			t.Fatalf("posições não contíguas: role %s na posição %d, esperava %d", role.ID, role.Position, i+1)
		}
		ids = append(ids, role.ID)
	}
	return ids
}

func newRolesForOrder(t *testing.T, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for range n {
		ids = append(ids, newTestRole(t).ID)
	}
	return ids
}

// TestCreateRoleAppendsAndDefaultsToNotSeparate garante que cada role nova
// vai para o fim da ordem e fica fora da lista separada, a não ser que peça.
func TestCreateRoleAppendsAndDefaultsToNotSeparate(t *testing.T) {
	_ = newTestServer(t, nil)

	first := newTestRole(t)
	second := newTestRole(t)
	if first.Position != 1 || second.Position != 2 {
		t.Errorf("esperava posições 1 e 2, obtive %d e %d", first.Position, second.Position)
	}
	if first.ShowMembersSeparately {
		t.Error("esperava show_members_separately false por padrão")
	}

	separate, _, err := CreateRoleWithMembers(testCtx(), "role_"+randHex(8), nil,
		models.RolePermissions{}, true, nil)
	if err != nil {
		t.Fatalf("CreateRoleWithMembers retornou erro: %v", err)
	}
	if !separate.ShowMembersSeparately || separate.Position != 3 {
		t.Errorf("esperava role separada na posição 3, obtive %+v", separate)
	}
	rolePositions(t)
}

// TestUpdateRoleKeepsDisplayFieldsWhenOmitted garante que um PUT sem
// show_members_separately mantém o valor gravado e que nenhum PUT muda a
// posição.
func TestUpdateRoleKeepsDisplayFieldsWhenOmitted(t *testing.T) {
	_ = newTestServer(t, nil)
	_ = newTestRole(t)
	role, _, err := CreateRoleWithMembers(testCtx(), "role_"+randHex(8), nil,
		models.RolePermissions{}, true, nil)
	if err != nil {
		t.Fatalf("CreateRoleWithMembers retornou erro: %v", err)
	}

	kept, err := UpdateRole(testCtx(), role.ID, RoleUpdate{Name: role.Name})
	if err != nil {
		t.Fatalf("UpdateRole retornou erro: %v", err)
	}
	if !kept.ShowMembersSeparately || kept.Position != role.Position {
		t.Errorf("PUT sem o campo mudou a exibição: %+v", kept)
	}

	off := false
	cleared, err := UpdateRole(testCtx(), role.ID, RoleUpdate{Name: role.Name, ShowMembersSeparately: &off})
	if err != nil {
		t.Fatalf("UpdateRole retornou erro: %v", err)
	}
	if cleared.ShowMembersSeparately || cleared.Position != role.Position {
		t.Errorf("esperava show_members_separately false e a mesma posição, obtive %+v", cleared)
	}
}

// TestChangeRolePosition cobre mover para baixo e para cima, posição
// desatualizada, posição fora do intervalo e role inexistente.
func TestChangeRolePosition(t *testing.T) {
	_ = newTestServer(t, nil)
	ids := newRolesForOrder(t, 4)

	moved, err := ChangeRolePosition(testCtx(), ids[0], 1, 3)
	if err != nil {
		t.Fatalf("ChangeRolePosition retornou erro: %v", err)
	}
	if moved.Position != 3 {
		t.Errorf("esperava a role na posição 3, obtive %d", moved.Position)
	}
	want := []string{ids[1], ids[2], ids[0], ids[3]}
	if got := rolePositions(t); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("esperava %v, obtive %v", want, got)
	}

	if _, err := ChangeRolePosition(testCtx(), ids[3], 4, 1); err != nil {
		t.Fatalf("ChangeRolePosition retornou erro: %v", err)
	}
	want = []string{ids[3], ids[1], ids[2], ids[0]}
	if got := rolePositions(t); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("esperava %v, obtive %v", want, got)
	}

	cases := []struct {
		name     string
		id       string
		old, new int
		want     error
	}{
		{"posição desatualizada", ids[3], 4, 2, ErrRolePositionConflict},
		{"abaixo do intervalo", ids[3], 1, 0, ErrInvalidRolePosition},
		{"acima do intervalo", ids[3], 1, 5, ErrInvalidRolePosition},
		{"role inexistente", randUUID(), 1, 2, ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ChangeRolePosition(testCtx(), tc.id, tc.old, tc.new); !errors.Is(err, tc.want) {
				t.Errorf("esperava %v, obtive %v", tc.want, err)
			}
			if got := rolePositions(t); fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("uma mudança recusada alterou a ordem: %v", got)
			}
		})
	}
}

// TestDeleteRoleClosesTheGap garante que excluir uma role sobe as de baixo
// uma posição, que a próxima role criada vai para o fim e que a exclusão
// continua removendo atribuições e permissões de canal.
func TestDeleteRoleClosesTheGap(t *testing.T) {
	_ = newTestServer(t, nil)
	ids := newRolesForOrder(t, 3)
	if _, err := ChangeRolePosition(testCtx(), ids[2], 3, 1); err != nil {
		t.Fatalf("ChangeRolePosition retornou erro: %v", err)
	}
	user := newTestUser(t)
	if _, err := AssignUserRole(testCtx(), user.ID, ids[0]); err != nil {
		t.Fatalf("AssignUserRole retornou erro: %v", err)
	}
	channel := newTestChannel(t)
	if _, err := UpdateChannelPermissions(testCtx(), channel.ID, ids[0],
		models.ChannelPermission{ReadChannel: true}); err != nil {
		t.Fatalf("falha ao dar permissão de canal: %v", err)
	}

	// Ordem: ids[2], ids[0], ids[1]; exclui a do meio.
	if err := DeleteRole(testCtx(), ids[0]); err != nil {
		t.Fatalf("DeleteRole retornou erro: %v", err)
	}
	want := []string{ids[2], ids[1]}
	if got := rolePositions(t); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("esperava %v, obtive %v", want, got)
	}

	roles, err := GetRolesByUser(testCtx(), user.ID)
	if err != nil || len(roles) != 0 {
		t.Errorf("a atribuição da role excluída ficou: %v (err=%v)", roles, err)
	}
	updated, err := GetChannelByID(testCtx(), channel.ID)
	if err != nil {
		t.Fatalf("GetChannelByID retornou erro: %v", err)
	}
	if _, ok := updated.Permissions[ids[0]]; ok {
		t.Error("a permissão de canal da role excluída ficou")
	}

	created := newTestRole(t)
	if created.Position != 3 {
		t.Errorf("esperava a role nova na posição 3, obtive %d", created.Position)
	}
	rolePositions(t)

	if err := DeleteRole(testCtx(), randUUID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("esperava ErrNotFound, obtive %v", err)
	}
	rolePositions(t)
}

// TestUserRoleListsFollowPosition garante que as roles de um usuário vêm na
// ordem de exibição, que é a que os clientes usam para escolher a cor.
func TestUserRoleListsFollowPosition(t *testing.T) {
	_ = newTestServer(t, nil)
	ids := newRolesForOrder(t, 3)
	user := newTestUser(t)
	for _, id := range ids {
		if _, err := AssignUserRole(testCtx(), user.ID, id); err != nil {
			t.Fatalf("AssignUserRole retornou erro: %v", err)
		}
	}
	if _, err := ChangeRolePosition(testCtx(), ids[2], 3, 1); err != nil {
		t.Fatalf("ChangeRolePosition retornou erro: %v", err)
	}
	want := fmt.Sprint([]string{ids[2], ids[0], ids[1]})

	roles, err := GetRolesByUser(testCtx(), user.ID)
	if err != nil {
		t.Fatalf("GetRolesByUser retornou erro: %v", err)
	}
	summaries, err := GetRoleSummariesByUser(testCtx(), user.ID)
	if err != nil {
		t.Fatalf("GetRoleSummariesByUser retornou erro: %v", err)
	}
	byUser, err := GetRoleSummariesByUsers(testCtx(), []string{user.ID})
	if err != nil {
		t.Fatalf("GetRoleSummariesByUsers retornou erro: %v", err)
	}

	roleIDs := func(n int, id func(int) string) string {
		out := make([]string, n)
		for i := range out {
			out[i] = id(i)
		}
		return fmt.Sprint(out)
	}
	if got := roleIDs(len(roles), func(i int) string { return roles[i].ID }); got != want {
		t.Errorf("GetRolesByUser: esperava %s, obtive %s", want, got)
	}
	if got := roleIDs(len(summaries), func(i int) string { return summaries[i].ID }); got != want {
		t.Errorf("GetRoleSummariesByUser: esperava %s, obtive %s", want, got)
	}
	list := byUser[user.ID]
	if got := roleIDs(len(list), func(i int) string { return list[i].ID }); got != want {
		t.Errorf("GetRoleSummariesByUsers: esperava %s, obtive %s", want, got)
	}
}

// TestConcurrentRoleOrderingStaysContiguous cria, move e exclui roles ao
// mesmo tempo (e cria canais e atribuições que travam as roles com FOR KEY
// SHARE) e confere que as posições terminam 1..n, sem repetição nem buraco,
// e que nenhuma operação trava.
func TestConcurrentRoleOrderingStaysContiguous(t *testing.T) {
	_ = newTestServer(t, nil)
	ids := newRolesForOrder(t, 6)
	user := newTestUser(t)

	ctx, cancel := context.WithTimeout(testCtx(), 30*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	run := func(op func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := op(); err != nil {
				errs <- err
			}
		}()
	}

	for i := range 6 {
		run(func() error {
			_, err := CreateRole(ctx, fmt.Sprintf("conc_%d_%s", i, randHex(4)), nil, models.RolePermissions{})
			return err
		})
		// Move sempre a partir da posição lida agora: um conflito é
		// esperado quando outra operação chega antes.
		run(func() error {
			role, err := GetRoleByID(ctx, ids[i])
			if errors.Is(err, ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			_, err = ChangeRolePosition(ctx, ids[i], role.Position, 1)
			if errors.Is(err, ErrRolePositionConflict) || errors.Is(err, ErrNotFound) ||
				errors.Is(err, ErrInvalidRolePosition) {
				return nil
			}
			return err
		})
		run(func() error {
			_, err := CreateChannelWithOptions(ctx, "conc_"+randHex(4), "text", "", nil, ids)
			if errors.Is(err, ErrInitialChannelRoleNotFound) {
				return nil
			}
			return err
		})
		// Só as roles que não são excluídas: atribuir uma role excluída
		// falharia pela foreign key, o que não é o que o teste mede.
		if i < 4 {
			run(func() error {
				_, err := AssignUserRole(ctx, user.ID, ids[i])
				return err
			})
		}
	}
	run(func() error { return DeleteRole(ctx, ids[5]) })
	run(func() error { return DeleteRole(ctx, ids[4]) })

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("operação concorrente falhou: %v", err)
	}
	if got := rolePositions(t); len(got) != 10 {
		t.Errorf("esperava 10 roles (6 + 6 criadas - 2 excluídas), obtive %d", len(got))
	}
}
