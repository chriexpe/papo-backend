package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"papo/internal/models"
)

const roleColumns = "id, name, color, permissions, position, show_members_separately, created_at"

const userRoleColumns = "user_id, role_id, assigned_at"

// ErrInitialRoleMemberNotFound indica que um dos usuários de users da
// criação da role não existe. Nesse caso a role não é criada.
var ErrInitialRoleMemberNotFound = errors.New("usuário inicial da role não encontrado")

// ErrRolePositionConflict indica que a role não está mais na posição que o
// cliente informou (outra mudança chegou antes).
var ErrRolePositionConflict = errors.New("posição da role desatualizada")

// ErrInvalidRolePosition indica que a posição informada está fora do
// intervalo de 1 até o número de roles.
var ErrInvalidRolePosition = errors.New("posição de role inválida")

// rolePositionLockKey é a chave do advisory lock que serializa tudo o que
// muda as posições das roles (criação, exclusão e mudança de posição). Com
// ele as posições continuam contíguas, de 1 até o número de roles, mesmo com
// escritas concorrentes; a constraint roles_position_unique é a garantia final.
const rolePositionLockKey = "papo:role-position"

// RoleUpdate são os campos que PUT /roles/:role_id grava. Name, Color e
// Permissions substituem os atuais, como o PUT sempre fez.
// ShowMembersSeparately nil mantém o valor gravado: um cliente que não
// conhece o campo não o desliga ao editar a role.
type RoleUpdate struct {
	Name                  string
	Color                 *string
	Permissions           models.RolePermissions
	ShowMembersSeparately *bool
}

// lockRolePositions toma o advisory lock das posições de roles até o fim
// da transação. Deve ser o primeiro comando da transação, antes de qualquer
// lock de linha, para as transações sempre esperarem na mesma ordem.
func lockRolePositions(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx,
		"SELECT pg_advisory_xact_lock(hashtext($1))",
		rolePositionLockKey,
	)
	return err
}

func scanRole(row rowScanner) (models.Role, error) {
	var role models.Role
	var permissions []byte
	err := row.Scan(
		&role.ID,
		&role.Name,
		&role.Color,
		&permissions,
		&role.Position,
		&role.ShowMembersSeparately,
		&role.CreatedAt,
	)
	if err != nil {
		return models.Role{}, err
	}

	role.Permissions = models.RolePermissions{}
	if len(permissions) > 0 {
		if err := json.Unmarshal(permissions, &role.Permissions); err != nil {
			return models.Role{}, fmt.Errorf("falha ao decodificar permissões da role: %w", err)
		}
	}

	return role, nil
}

func scanUserRole(row rowScanner) (models.UserRole, error) {
	var userRole models.UserRole
	err := row.Scan(
		&userRole.UserID,
		&userRole.RoleID,
		&userRole.AssignedAt,
	)
	if err != nil {
		return models.UserRole{}, err
	}

	return userRole, nil
}

// CreateRole cria uma nova role, fora da lista de membros separada, e
// retorna o registro criado.
func CreateRole(ctx context.Context, name string, color *string, permissions models.RolePermissions) (models.Role, error) {
	role, _, err := CreateRoleWithMembers(ctx, name, color, permissions, false, nil)
	return role, err
}

// CreateRoleWithMembers cria a role já atribuída aos usuários de users, na
// mesma transação, e retorna a role e os ids canônicos de quem a recebeu
// (sem repetições, na ordem de users).
//
// Antes, o cliente criava a role e depois atribuía cada pessoa em uma
// requisição separada; se uma atribuição falhasse no meio, a role ficava
// criada só com parte das pessoas. Aqui ou a role nasce com todas, ou não é
// criada: um usuário inexistente reverte tudo e retorna
// ErrInitialRoleMemberNotFound.
//
// A role nova fica na última posição (número de roles + 1).
func CreateRoleWithMembers(ctx context.Context, name string, color *string, permissions models.RolePermissions, showMembersSeparately bool, users []string) (models.Role, []string, error) {
	permissionJSON, err := json.Marshal(permissions)
	if err != nil {
		return models.Role{}, nil, fmt.Errorf("falha ao codificar permissões da role: %w", err)
	}

	tx, err := GetDB().BeginTx(ctx, nil)
	if err != nil {
		return models.Role{}, nil, fmt.Errorf("falha ao criar role: %w", err)
	}
	defer tx.Rollback()

	if err := lockRolePositions(ctx, tx); err != nil {
		return models.Role{}, nil, fmt.Errorf("falha ao criar role: %w", err)
	}

	row := tx.QueryRowContext(ctx,
		`INSERT INTO roles (name, color, permissions, show_members_separately, position)
		 VALUES ($1, $2, $3, $4, (SELECT COALESCE(MAX(position), 0) + 1 FROM roles))
		 RETURNING `+roleColumns,
		name, color, string(permissionJSON), showMembersSeparately,
	)

	role, err := scanRole(row)
	if err != nil {
		return models.Role{}, nil, mapStorageError(err)
	}

	members := make([]string, 0, len(users))
	seen := make(map[string]bool, len(users))
	for _, userID := range users {
		// Repetir a mesma pessoa em users não é erro: ela recebe a role
		// uma vez só.
		if seen[userID] {
			continue
		}
		seen[userID] = true

		// id::text compara sem converter o parâmetro para UUID: um valor que
		// não é UUID vira "não encontrado" em vez de erro do banco.
		var memberID string
		err := tx.QueryRowContext(ctx,
			`INSERT INTO user_roles (user_id, role_id)
			 SELECT id, $2::uuid FROM users WHERE id::text = $1
			 RETURNING user_id`,
			userID, role.ID,
		).Scan(&memberID)
		if errors.Is(err, sql.ErrNoRows) {
			return models.Role{}, nil, ErrInitialRoleMemberNotFound
		}
		if err != nil {
			return models.Role{}, nil, fmt.Errorf("falha ao atribuir a role inicial: %w", err)
		}
		members = append(members, memberID)
	}

	if err := tx.Commit(); err != nil {
		return models.Role{}, nil, fmt.Errorf("falha ao criar role: %w", err)
	}

	return role, members, nil
}

// GetRoleByID busca uma role pelo id.
func GetRoleByID(ctx context.Context, id string) (models.Role, error) {
	row := GetDB().QueryRowContext(ctx,
		"SELECT "+roleColumns+" FROM roles WHERE id = $1",
		id,
	)

	role, err := scanRole(row)
	if err != nil {
		return models.Role{}, mapStorageError(err)
	}

	return role, nil
}

// ListRoles lista as roles na ordem de exibição (position).
func ListRoles(ctx context.Context) ([]models.Role, error) {
	rows, err := GetDB().QueryContext(ctx,
		"SELECT "+roleColumns+" FROM roles ORDER BY position",
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar roles: %w", err)
	}
	defer rows.Close()

	roles := make([]models.Role, 0)
	for rows.Next() {
		role, err := scanRole(rows)
		if err != nil {
			return nil, fmt.Errorf("falha ao ler role: %w", err)
		}
		roles = append(roles, role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar roles: %w", err)
	}

	return roles, nil
}

// UpdateRole grava os campos de update na role (veja RoleUpdate) e retorna
// o registro atualizado. A posição não muda aqui: só ChangeRolePosition a
// altera.
func UpdateRole(ctx context.Context, id string, update RoleUpdate) (models.Role, error) {
	permissionJSON, err := json.Marshal(update.Permissions)
	if err != nil {
		return models.Role{}, fmt.Errorf("falha ao codificar permissões da role: %w", err)
	}

	// $5 nulo (campo ausente) mantém show_members_separately.
	row := GetDB().QueryRowContext(ctx,
		`UPDATE roles
		 SET name = $2, color = $3, permissions = $4,
		     show_members_separately = COALESCE($5, show_members_separately)
		 WHERE id = $1
		 RETURNING `+roleColumns,
		id, update.Name, update.Color, string(permissionJSON), update.ShowMembersSeparately,
	)

	updated, err := scanRole(row)
	if err != nil {
		return models.Role{}, mapStorageError(err)
	}

	return updated, nil
}

// DeleteRole deleta uma role por id e remove sua entrada das permissões
// de todos os canais, de maneira atômica
// na table user_roles isso já ocorre no cascade.
// As roles abaixo da excluída sobem uma posição, para as posições
// continuarem contíguas.
func DeleteRole(ctx context.Context, id string) error {
	tx, err := GetDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}
	defer tx.Rollback()

	if err := lockRolePositions(ctx, tx); err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		"UPDATE channels SET permissions = permissions - $1 WHERE permissions ? $1",
		id,
	); err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}

	var deletedPosition int
	err = tx.QueryRowContext(ctx,
		"DELETE FROM roles WHERE id = $1 RETURNING position",
		id,
	).Scan(&deletedPosition)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		"UPDATE roles SET position = position - 1 WHERE position > $1",
		deletedPosition,
	); err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("falha ao excluir role: %w", err)
	}

	return nil
}

// ChangeRolePosition move a role de oldPosition para newPosition e desloca
// as roles entre as duas posições, mantendo as posições contíguas (de 1 até
// o número de roles). Mudar a posição só muda a ordem de exibição; nenhuma
// permissão depende dela.
//
// oldPosition é a posição que o cliente viu: se a role já não está nela,
// outra mudança chegou antes e nada é alterado (ErrRolePositionConflict).
// Retorna ErrNotFound quando a role não existe e ErrInvalidRolePosition
// quando newPosition está fora do intervalo.
func ChangeRolePosition(ctx context.Context, id string, oldPosition, newPosition int) (models.Role, error) {
	tx, err := GetDB().BeginTx(ctx, nil)
	if err != nil {
		return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
	}
	defer tx.Rollback()

	// O advisory lock serializa as mudanças de posição; nenhum lock de linha
	// é necessário para ler a posição atual.
	if err := lockRolePositions(ctx, tx); err != nil {
		return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
	}

	var current int
	if err := tx.QueryRowContext(ctx,
		"SELECT position FROM roles WHERE id = $1",
		id,
	).Scan(&current); err != nil {
		return models.Role{}, mapStorageError(err)
	}
	if current != oldPosition {
		return models.Role{}, ErrRolePositionConflict
	}

	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM roles").Scan(&count); err != nil {
		return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
	}
	if newPosition < 1 || newPosition > count {
		return models.Role{}, ErrInvalidRolePosition
	}

	// Desloca as roles entre a posição atual e a nova para abrir espaço; a
	// role movida divide uma posição com uma vizinha até o UPDATE seguinte
	// (roles_position_unique é conferida no commit).
	if newPosition > oldPosition {
		if _, err := tx.ExecContext(ctx,
			"UPDATE roles SET position = position - 1 WHERE position > $1 AND position <= $2",
			oldPosition, newPosition,
		); err != nil {
			return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
		}
	} else if newPosition < oldPosition {
		if _, err := tx.ExecContext(ctx,
			"UPDATE roles SET position = position + 1 WHERE position >= $1 AND position < $2",
			newPosition, oldPosition,
		); err != nil {
			return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
		}
	}

	row := tx.QueryRowContext(ctx,
		"UPDATE roles SET position = $2 WHERE id = $1 RETURNING "+roleColumns,
		id, newPosition,
	)
	role, err := scanRole(row)
	if err != nil {
		return models.Role{}, mapStorageError(err)
	}

	if err := tx.Commit(); err != nil {
		return models.Role{}, fmt.Errorf("falha ao mudar posição da role: %w", err)
	}

	return role, nil
}

// AssignUserRole atribui uma role a um usuário e retorna o registro criado.
// Atribuir a mesma role duas vezes retorna ErrUniqueViolation.
func AssignUserRole(ctx context.Context, userID, roleID string) (models.UserRole, error) {
	row := GetDB().QueryRowContext(ctx,
		"INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2) RETURNING "+userRoleColumns,
		userID, roleID,
	)

	userRole, err := scanUserRole(row)
	if err != nil {
		return models.UserRole{}, mapStorageError(err)
	}

	return userRole, nil
}

// GetUserRole retorna a atribuição de uma role a um usuário.
func GetUserRole(ctx context.Context, userID, roleID string) (models.UserRole, error) {
	row := GetDB().QueryRowContext(ctx,
		"SELECT "+userRoleColumns+" FROM user_roles WHERE user_id = $1 AND role_id = $2",
		userID, roleID,
	)

	userRole, err := scanUserRole(row)
	if err != nil {
		return models.UserRole{}, mapStorageError(err)
	}

	return userRole, nil
}

// RemoveUserRole remove a atribuição de uma role de um usuário.
func RemoveUserRole(ctx context.Context, userID, roleID string) error {
	result, err := GetDB().ExecContext(ctx,
		"DELETE FROM user_roles WHERE user_id = $1 AND role_id = $2",
		userID, roleID,
	)
	if err != nil {
		return fmt.Errorf("falha ao remover role do usuário: %w", err)
	}

	if n, _ := result.RowsAffected(); n == 0 {
		return ErrNotFound
	}

	return nil
}

// GetRolesByUser retorna as roles atribuídas a um usuário, na ordem de
// exibição (position).
func GetRolesByUser(ctx context.Context, userID string) ([]models.Role, error) {
	rows, err := GetDB().QueryContext(ctx,
		`SELECT r.`+roleColumns+`
		 FROM roles r
		 JOIN user_roles ur ON ur.role_id = r.id
		 WHERE ur.user_id = $1
		 ORDER BY r.position`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar roles do usuário: %w", err)
	}
	defer rows.Close()

	roles := make([]models.Role, 0)
	for rows.Next() {
		role, err := scanRole(rows)
		if err != nil {
			return nil, fmt.Errorf("falha ao ler role: %w", err)
		}
		roles = append(roles, role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar roles do usuário: %w", err)
	}

	return roles, nil
}

// GetRoleSummariesByUser retorna as roles atribuídas a um usuário
// (id, nome e cor), na ordem de exibição (position).
func GetRoleSummariesByUser(ctx context.Context, userID string) ([]models.RoleSummary, error) {
	rows, err := GetDB().QueryContext(ctx,
		`SELECT r.id, r.name, r.color
		 FROM roles r
		 JOIN user_roles ur ON ur.role_id = r.id
		 WHERE ur.user_id = $1
		 ORDER BY r.position`,
		userID,
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar roles do usuário: %w", err)
	}
	defer rows.Close()

	roles := make([]models.RoleSummary, 0)
	for rows.Next() {
		var role models.RoleSummary
		if err := rows.Scan(&role.ID, &role.Name, &role.Color); err != nil {
			return nil, fmt.Errorf("falha ao ler role: %w", err)
		}
		roles = append(roles, role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar roles do usuário: %w", err)
	}

	return roles, nil
}

// GetRoleSummariesByUsers retorna as roles atribuídas a cada um dos usuários
// informados (id, nome e cor), agrupadas por user_id e na ordem de exibição
// (position). Todos os ids informados
// aparecem no mapa (usuários sem roles recebem fatia vazia).
func GetRoleSummariesByUsers(ctx context.Context, userIDs []string) (map[string][]models.RoleSummary, error) {
	rolesByUser := make(map[string][]models.RoleSummary, len(userIDs))
	for _, id := range userIDs {
		rolesByUser[id] = make([]models.RoleSummary, 0)
	}
	if len(userIDs) == 0 {
		return rolesByUser, nil
	}

	rows, err := GetDB().QueryContext(ctx,
		`SELECT ur.user_id, r.id, r.name, r.color
		 FROM user_roles ur
		 JOIN roles r ON r.id = ur.role_id
		 WHERE ur.user_id = ANY($1)
		 ORDER BY ur.user_id, r.position`,
		userIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar roles dos usuários: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var userID string
		var role models.RoleSummary
		if err := rows.Scan(&userID, &role.ID, &role.Name, &role.Color); err != nil {
			return nil, fmt.Errorf("falha ao ler role: %w", err)
		}
		rolesByUser[userID] = append(rolesByUser[userID], role)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar roles dos usuários: %w", err)
	}

	return rolesByUser, nil
}

// GetUsersByRoles retorna os ids distintos dos usuários atribuídos a ao
// menos uma das roles informadas.
func GetUsersByRoles(ctx context.Context, roleIDs []string) ([]string, error) {
	if len(roleIDs) == 0 {
		return []string{}, nil
	}

	rows, err := GetDB().QueryContext(ctx,
		"SELECT DISTINCT user_id FROM user_roles WHERE role_id = ANY($1) ORDER BY user_id",
		roleIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar usuários das roles: %w", err)
	}
	defer rows.Close()

	userIDs := make([]string, 0)
	for rows.Next() {
		var userID string
		if err := rows.Scan(&userID); err != nil {
			return nil, fmt.Errorf("falha ao ler usuário: %w", err)
		}
		userIDs = append(userIDs, userID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar usuários das roles: %w", err)
	}

	return userIDs, nil
}

// GetUsersByRole retorna os ids dos usuários atribuídos a uma role.
func GetUsersByRole(ctx context.Context, roleID string) ([]string, error) {
	rows, err := GetDB().QueryContext(ctx,
		"SELECT user_id FROM user_roles WHERE role_id = $1 ORDER BY user_id",
		roleID,
	)
	if err != nil {
		return nil, fmt.Errorf("falha ao listar usuários da role: %w", err)
	}
	defer rows.Close()

	userIDs := make([]string, 0)
	for rows.Next() {
		var userID string
		if err := rows.Scan(&userID); err != nil {
			return nil, fmt.Errorf("falha ao ler usuário da role: %w", err)
		}
		userIDs = append(userIDs, userID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("falha ao listar usuários da role: %w", err)
	}

	return userIDs, nil
}
