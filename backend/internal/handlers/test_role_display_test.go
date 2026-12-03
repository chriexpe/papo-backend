package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"papo/internal/models"

	ws "github.com/gorilla/websocket"
	"github.com/labstack/echo/v4"
)

// --- exibição de roles: show_members_separately, position e roles_update ---

// decodeRole decodifica a role de uma resposta 200/201 e falha com outro status.
func decodeRole(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) models.Role {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("esperava status %d, obtive %d (corpo: %s)", wantStatus, rec.Code, rec.Body.String())
	}
	var role models.Role
	if err := json.Unmarshal(rec.Body.Bytes(), &role); err != nil {
		t.Fatalf("falha ao decodificar role: %v", err)
	}
	return role
}

// postRole cria uma role por POST /roles com o corpo dado.
func postRole(t *testing.T, e *echo.Echo, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	return do(t, e, http.MethodPost, "/roles", data, authCookie(token))
}

// moveRole envia PUT /roles/:role_id/change_position.
func moveRole(t *testing.T, e *echo.Echo, token, roleID string, oldPosition, newPosition int) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(map[string]int{"old_position": oldPosition, "new_position": newPosition})
	return do(t, e, http.MethodPut, "/roles/"+roleID+"/change_position", data, authCookie(token))
}

// listRoleIDs lê GET /roles e retorna os ids na ordem da resposta.
func listRoleIDs(t *testing.T, e *echo.Echo, token string) []string {
	t.Helper()
	rec := do(t, e, http.MethodGet, "/roles", nil, authCookie(token))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /roles: status %d (corpo: %s)", rec.Code, rec.Body.String())
	}
	var resp roleListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("falha ao decodificar roles: %v", err)
	}
	ids := make([]string, len(resp.Roles))
	for i, role := range resp.Roles {
		if role.Position != i+1 {
			t.Errorf("role %s na posição %d da lista com position %d", role.ID, i+1, role.Position)
		}
		ids[i] = role.ID
	}
	return ids
}

// assertRolesUpdateEvent lê o próximo evento e confere que é exatamente
// {"type":"roles_update"}.
func assertRolesUpdateEvent(t *testing.T, conn *ws.Conn) {
	t.Helper()
	data := readWSMessage(t, conn)
	if string(data) != `{"type":"roles_update"}` {
		t.Fatalf(`esperava {"type":"roles_update"}, obtive %s`, data)
	}
}

// TestCreateRoleShowMembersSeparately garante que POST /roles grava
// show_members_separately quando vem, assume false quando não vem (clientes
// antigos) e põe cada role nova no fim da ordem.
func TestCreateRoleShowMembersSeparately(t *testing.T) {
	e := newApp()
	ownerID, token := registerAndLogin(t, e)
	createServerFor(t, ownerID)

	legacy := decodeRole(t, postRole(t, e, token, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated)
	if legacy.ShowMembersSeparately || legacy.Position != 1 {
		t.Errorf("esperava role comum na posição 1, obtive %+v", legacy)
	}

	separate := decodeRole(t, postRole(t, e, token, map[string]any{
		"name":                    "role_" + randHex(4),
		"show_members_separately": true,
	}), http.StatusCreated)
	if !separate.ShowMembersSeparately || separate.Position != 2 {
		t.Errorf("esperava role separada na posição 2, obtive %+v", separate)
	}
}

// TestUpdateRoleWithoutDisplayFieldsKeepsThem garante que um PUT de cliente
// antigo (sem show_members_separately) não desliga o grupo separado nem muda
// a posição, e que um false explícito desliga.
func TestUpdateRoleWithoutDisplayFieldsKeepsThem(t *testing.T) {
	e := newApp()
	ownerID, token := registerAndLogin(t, e)
	createServerFor(t, ownerID)
	_ = decodeRole(t, postRole(t, e, token, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated)
	role := decodeRole(t, postRole(t, e, token, map[string]any{
		"name":                    "role_" + randHex(4),
		"show_members_separately": true,
	}), http.StatusCreated)

	legacyBody, _ := json.Marshal(map[string]any{
		"name":        role.Name + "x",
		"color":       "#00FF00",
		"permissions": models.RolePermissions{PinMessage: true},
	})
	kept := decodeRole(t, do(t, e, http.MethodPut, "/roles/"+role.ID, legacyBody, authCookie(token)), http.StatusOK)
	if !kept.ShowMembersSeparately || kept.Position != role.Position {
		t.Errorf("PUT sem o campo mudou a exibição: %+v", kept)
	}
	if !kept.Permissions.PinMessage || kept.Color == nil || *kept.Color != "#00FF00" {
		t.Errorf("PUT não gravou os campos de sempre: %+v", kept)
	}

	offBody, _ := json.Marshal(map[string]any{"name": kept.Name, "show_members_separately": false})
	off := decodeRole(t, do(t, e, http.MethodPut, "/roles/"+role.ID, offBody, authCookie(token)), http.StatusOK)
	if off.ShowMembersSeparately || off.Position != role.Position {
		t.Errorf("esperava show_members_separately false na mesma posição, obtive %+v", off)
	}
}

// TestChangeRolePositionRoute cobre a reordenação e as respostas de erro de
// PUT /roles/:role_id/change_position, e confere que a ordem só muda quando a
// resposta é 200.
func TestChangeRolePositionRoute(t *testing.T) {
	e := newApp()
	ownerID, ownerToken := registerAndLogin(t, e)
	_, strangerToken := registerAndLogin(t, e)
	createServerFor(t, ownerID)
	var ids []string
	for range 3 {
		ids = append(ids, decodeRole(t, postRole(t, e, ownerToken, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated).ID)
	}

	moved := decodeRole(t, moveRole(t, e, ownerToken, ids[2], 3, 1), http.StatusOK)
	if moved.Position != 1 {
		t.Errorf("esperava a role na posição 1, obtive %d", moved.Position)
	}
	want := []string{ids[2], ids[0], ids[1]}
	assertOrder := func(t *testing.T) {
		t.Helper()
		if got := listRoleIDs(t, e, ownerToken); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
			t.Errorf("esperava a ordem %v, obtive %v", want, got)
		}
	}
	assertOrder(t)

	cases := []struct {
		name   string
		token  string
		roleID string
		body   []byte
		status int
	}{
		{"posição desatualizada", ownerToken, ids[2], []byte(`{"old_position":3,"new_position":2}`), http.StatusConflict},
		{"nova posição zero", ownerToken, ids[2], []byte(`{"old_position":1,"new_position":0}`), http.StatusBadRequest},
		{"nova posição além do fim", ownerToken, ids[2], []byte(`{"old_position":1,"new_position":4}`), http.StatusBadRequest},
		{"corpo sem posições", ownerToken, ids[2], []byte(`{}`), http.StatusBadRequest},
		{"corpo inválido", ownerToken, ids[2], []byte(`{"old_position":"1"}`), http.StatusBadRequest},
		{"role inexistente", ownerToken, randUUID(), []byte(`{"old_position":1,"new_position":2}`), http.StatusNotFound},
		{"role_id que não é UUID", ownerToken, "nao-e-uuid", []byte(`{"old_position":1,"new_position":2}`), http.StatusNotFound},
		{"sem manage_roles", strangerToken, ids[2], []byte(`{"old_position":1,"new_position":2}`), http.StatusForbidden},
		{"sem token", "", ids[2], []byte(`{"old_position":1,"new_position":2}`), http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cookie *http.Cookie
			if tc.token != "" {
				cookie = authCookie(tc.token)
			}
			rec := do(t, e, http.MethodPut, "/roles/"+tc.roleID+"/change_position", tc.body, cookie)
			if rec.Code != tc.status {
				t.Errorf("esperava status %d, obtive %d (corpo: %s)", tc.status, rec.Code, rec.Body.String())
			}
			assertOrder(t)
		})
	}

	// Criar e excluir depois de reordenar: a nova vai para o fim e a
	// exclusão fecha o buraco.
	created := decodeRole(t, postRole(t, e, ownerToken, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated)
	if created.Position != 4 {
		t.Errorf("esperava a role nova na posição 4, obtive %d", created.Position)
	}
	if rec := do(t, e, http.MethodDelete, "/roles/"+ids[0], nil, authCookie(ownerToken)); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /roles: status %d (corpo: %s)", rec.Code, rec.Body.String())
	}
	want = []string{ids[2], ids[1], created.ID}
	if got := listRoleIDs(t, e, ownerToken); len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Errorf("esperava a ordem %v, obtive %v", want, got)
	}
}

// TestRolePositionDoesNotChangePermissions garante que a ordem é só de
// exibição: quem tem manage_roles por uma role continua podendo gerenciar
// roles com ela em qualquer posição, inclusive abaixo das roles que gerencia,
// e quem não tem continua sem poder.
func TestRolePositionDoesNotChangePermissions(t *testing.T) {
	e := newApp()
	ownerID, ownerToken := registerAndLogin(t, e)
	managerID, managerToken := registerAndLogin(t, e)
	_, memberToken := registerAndLogin(t, e)
	createServerFor(t, ownerID)

	managerRole := decodeRole(t, postRole(t, e, ownerToken, map[string]any{
		"name":        "role_" + randHex(4),
		"permissions": models.RolePermissions{ManageRoles: true},
	}), http.StatusCreated)
	assignRoleToUser(t, managerID, managerRole.ID)
	other := decodeRole(t, postRole(t, e, ownerToken, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated)

	// A role do gerente vai para baixo da outra.
	decodeRole(t, moveRole(t, e, managerToken, managerRole.ID, 1, 2), http.StatusOK)

	// Continua gerenciando, inclusive a role que agora está acima da sua.
	decodeRole(t, moveRole(t, e, managerToken, other.ID, 1, 2), http.StatusOK)
	editBody, _ := json.Marshal(map[string]any{"name": other.Name + "x"})
	decodeRole(t, do(t, e, http.MethodPut, "/roles/"+other.ID, editBody, authCookie(managerToken)), http.StatusOK)

	// Quem não tem manage_roles continua sem poder, com qualquer ordem.
	assertProblem(t, moveRole(t, e, memberToken, other.ID, 2, 1), http.StatusForbidden, "forbidden",
		"Acesso negado", "usuário não possui a permissão necessária para esta operação")
}

// TestRoleDefinitionChangesBroadcastRolesUpdate garante que criar, editar,
// mover e excluir uma role distribui roles_update depois da mudança, que a
// criação com membros o envia antes dos role_add, e que as mudanças que
// falham não distribuem nada: o próximo evento depois delas é o da mudança
// seguinte bem sucedida.
func TestRoleDefinitionChangesBroadcastRolesUpdate(t *testing.T) {
	e := newApp()
	ownerID, ownerToken := registerAndLogin(t, e)
	memberID, memberToken := registerAndLogin(t, e)
	createServerFor(t, ownerID)
	existing := decodeRole(t, postRole(t, e, ownerToken, map[string]any{"name": "role_" + randHex(4)}), http.StatusCreated)
	conn := openEventSocket(t, e, ownerToken)

	created := decodeRole(t, postRole(t, e, ownerToken, map[string]any{
		"name":  "role_" + randHex(4),
		"users": []string{memberID},
	}), http.StatusCreated)
	assertRolesUpdateEvent(t, conn)
	assertRoleEvent(t, conn, "role_add", memberID, created.ID)

	editBody, _ := json.Marshal(map[string]any{"name": created.Name, "show_members_separately": true})
	decodeRole(t, do(t, e, http.MethodPut, "/roles/"+created.ID, editBody, authCookie(ownerToken)), http.StatusOK)
	assertRolesUpdateEvent(t, conn)

	decodeRole(t, moveRole(t, e, ownerToken, created.ID, 2, 1), http.StatusOK)
	assertRolesUpdateEvent(t, conn)

	// Falhas: nenhuma distribui roles_update.
	failures := []struct {
		name   string
		rec    func() *httptest.ResponseRecorder
		status int
	}{
		{"criar com nome em uso", func() *httptest.ResponseRecorder {
			return postRole(t, e, ownerToken, map[string]any{"name": existing.Name})
		}, http.StatusConflict},
		{"criar sem permissão", func() *httptest.ResponseRecorder {
			return postRole(t, e, memberToken, map[string]any{"name": "role_" + randHex(4)})
		}, http.StatusForbidden},
		{"editar com cor inválida", func() *httptest.ResponseRecorder {
			body, _ := json.Marshal(map[string]any{"name": created.Name, "color": "red"})
			return do(t, e, http.MethodPut, "/roles/"+created.ID, body, authCookie(ownerToken))
		}, http.StatusBadRequest},
		{"mover de posição desatualizada", func() *httptest.ResponseRecorder {
			return moveRole(t, e, ownerToken, created.ID, 2, 1)
		}, http.StatusConflict},
		{"excluir role inexistente", func() *httptest.ResponseRecorder {
			return do(t, e, http.MethodDelete, "/roles/"+randUUID(), nil, authCookie(ownerToken))
		}, http.StatusNotFound},
	}
	for _, f := range failures {
		if rec := f.rec(); rec.Code != f.status {
			t.Errorf("%s: esperava status %d, obtive %d (corpo: %s)", f.name, f.status, rec.Code, rec.Body.String())
		}
	}

	// O próximo evento é o role_add de uma atribuição: um roles_update
	// distribuído por alguma falha apareceria antes dele.
	assignBody, _ := json.Marshal(map[string]string{"role_id": existing.ID})
	if rec := do(t, e, http.MethodPost, "/users/"+memberID+"/roles", assignBody, authCookie(ownerToken)); rec.Code != http.StatusCreated {
		t.Fatalf("POST /users/:user_id/roles: status %d (corpo: %s)", rec.Code, rec.Body.String())
	}
	assertRoleEvent(t, conn, "role_add", memberID, existing.ID)

	// Excluir distribui roles_update (e nenhum role_remove: as atribuições
	// somem com a role).
	if rec := do(t, e, http.MethodDelete, "/roles/"+existing.ID, nil, authCookie(ownerToken)); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /roles: status %d (corpo: %s)", rec.Code, rec.Body.String())
	}
	assertRolesUpdateEvent(t, conn)
}
