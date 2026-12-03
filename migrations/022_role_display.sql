-- +goose Up
-- Metadados de exibição das roles. Nenhum dos dois afeta permissões: são só
-- para os clientes montarem a lista de membros e a cor dos nomes.

-- show_members_separately: os membros da role aparecem num grupo próprio na
-- lista de membros ("Mostrar membros separadamente"). As roles existentes
-- continuam fora disso.
ALTER TABLE roles
    ADD COLUMN show_members_separately BOOLEAN NOT NULL DEFAULT false;

-- position: ordem de exibição das roles, contígua de 1 até o número de
-- roles; 1 é a primeira (a mais alta). Não é hierarquia de permissões.
-- As roles existentes ficam na ordem em que as listas já as devolviam
-- (created_at, id), então nada muda de lugar para os clientes.
ALTER TABLE roles ADD COLUMN position INTEGER;

UPDATE roles
SET position = ordered.position
FROM (
    SELECT id, row_number() OVER (ORDER BY created_at, id) AS position
    FROM roles
) AS ordered
WHERE roles.id = ordered.id;

ALTER TABLE roles ALTER COLUMN position SET NOT NULL;

ALTER TABLE roles
    ADD CONSTRAINT roles_position_positive CHECK (position >= 1);

-- Duas roles nunca dividem uma posição. INITIALLY DEFERRED porque mover
-- uma role primeiro desloca as vizinhas e só depois grava a posição nova:
-- entre os dois comandos duas roles dividem uma posição, e a unicidade é
-- conferida no commit. Por ser DEFERRABLE, o índice não serve de chave para
-- foreign keys, então mudar position não bloqueia os FOR KEY SHARE de quem
-- atribui a role ou cria canais com ela.
ALTER TABLE roles
    ADD CONSTRAINT roles_position_unique UNIQUE (position)
    DEFERRABLE INITIALLY DEFERRED;

-- +goose Down
ALTER TABLE roles DROP CONSTRAINT IF EXISTS roles_position_unique;
ALTER TABLE roles DROP CONSTRAINT IF EXISTS roles_position_positive;
ALTER TABLE roles DROP COLUMN IF EXISTS position;
ALTER TABLE roles DROP COLUMN IF EXISTS show_members_separately;
