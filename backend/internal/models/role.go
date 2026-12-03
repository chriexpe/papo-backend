package models

import "time"

// RolePermissions define as permissões de uma role (JSONB role_permissions).
type RolePermissions struct {
	ManageServer    bool `json:"manage_server"`
	ManageChannels  bool `json:"manage_channels"`
	ManageRoles     bool `json:"manage_roles"`
	ManageWebhooks  bool `json:"manage_webhooks"`
	BanMembers      bool `json:"ban_members"`
	PinMessage      bool `json:"pin_message"`
	EveryoneMessage bool `json:"everyone_message"`
	SendAttachment  bool `json:"send_attachment"`
}

// Role representa a tabela roles.
//
// Position e ShowMembersSeparately são só de exibição e não entram em
// nenhuma checagem de permissão: Position é a ordem das roles (contígua, 1 é
// a primeira) e ShowMembersSeparately põe os membros da role num grupo
// próprio na lista de membros.
type Role struct {
	ID                    string          `db:"id" json:"id"`
	Name                  string          `db:"name" json:"name"`
	Color                 *string         `db:"color" json:"color"`
	Permissions           RolePermissions `db:"permissions" json:"permissions"`
	Position              int             `db:"position" json:"position"`
	ShowMembersSeparately bool            `db:"show_members_separately" json:"show_members_separately"`
	CreatedAt             time.Time       `db:"created_at" json:"created_at"`
}

// RoleSummary é a visão reduzida de role exposta nas respostas de usuário
// (whoami, profile e listagem de usuários): id, nome e cor. As listas de
// RoleSummary vêm na ordem de exibição das roles (position).
type RoleSummary struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Color *string `json:"color"`
}
