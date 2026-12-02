package timesheet

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

type department struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id"`
}
type person struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	DepartmentIDs []string `json:"department_ids"`
}
type configuration struct {
	Version     int64        `json:"version"`
	Selected    []string     `json:"selected"`
	Departments []department `json:"departments"`
	People      []person     `json:"people"`
}
type scopeUpdate struct {
	Version  int64    `json:"version"`
	Selected []string `json:"selected"`
}

func isAdmin(ctx context.Context, db queryer, actor identity.Principal) (bool, error) {
	var yes bool
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM accounts a JOIN role_grants g ON
		(g.tenant_key,g.app_id,g.account_id)=(a.tenant_key,a.app_id,a.id)
		WHERE (a.tenant_key,a.app_id,a.id)=($1,$2,$3) AND a.active AND a.open_id IS NOT DISTINCT FROM nullif($4,'')
		AND g.role='system_admin' AND g.project_id IS NULL AND g.revoked_at IS NULL)`, actorArgs(actor)...).Scan(&yes)
	return yes, err
}

func (s *Service) scope(ctx context.Context, db queryer, actor identity.Principal) (configuration, error) {
	out := configuration{Selected: []string{}, Departments: []department{}, People: []person{}}
	admin, err := isAdmin(ctx, db, actor)
	if err != nil {
		return out, err
	}
	if !admin {
		return out, errForbidden
	}
	args := []any{actor.TenantKey, actor.AppID}
	var snapshot int64
	err = db.QueryRow(ctx, `SELECT coalesce((SELECT active_version FROM directory_sources WHERE (tenant_key,app_id)=($1,$2) AND visible),0)`, args...).Scan(&snapshot)
	if err != nil {
		return out, err
	}
	rows, err := db.Query(ctx, `SELECT id,name,coalesce(parent_id,'') FROM departments
		WHERE (tenant_key,app_id,snapshot_version)=($1,$2,$3) ORDER BY name,id`, append(args, snapshot)...)
	if err != nil {
		return out, err
	}
	out.Departments, err = pgx.CollectRows(rows, pgx.RowToStructByPos[department])
	if err != nil {
		return out, err
	}
	if out.Departments == nil {
		out.Departments = []department{}
	}
	rows, err = db.Query(ctx, `SELECT a.id,coalesce(nullif(a.name,''),a.id),ARRAY(SELECT d.department_id FROM department_memberships d
			WHERE (d.tenant_key,d.app_id,d.snapshot_version,d.open_id)=(a.tenant_key,a.app_id,$3,a.open_id)
			ORDER BY d.department_id)
		FROM accounts a WHERE (a.tenant_key,a.app_id)=($1,$2) AND a.active ORDER BY a.name,a.id`, append(args, snapshot)...)
	if err != nil {
		return out, err
	}
	out.People, err = pgx.CollectRows(rows, pgx.RowToStructByPos[person])
	if err != nil {
		return out, err
	}
	if out.People == nil {
		out.People = []person{}
	}
	err = db.QueryRow(ctx, `SELECT version,ARRAY(SELECT a.id FROM accounts a WHERE (a.tenant_key,a.app_id)=(s.tenant_key,s.app_id)
		AND a.active AND a.id=ANY(s.selected) ORDER BY a.id) FROM timesheet_scopes s WHERE (s.tenant_key,s.app_id)=($1,$2)`, args...).Scan(&out.Version, &out.Selected)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return out, err
}

func (s *Service) updateScope(ctx context.Context, actor identity.Principal, input scopeUpdate) (configuration, error) {
	out := configuration{}
	if input.Version < 0 || input.Selected == nil || len(input.Selected) > 50000 {
		return out, errInput
	}
	err := s.Roles.WithOrganizationMutation(ctx, func(tx pgx.Tx) error {
		current, err := s.scope(ctx, tx, actor)
		if err != nil {
			return err
		}
		if current.Version != input.Version {
			return errConflict
		}
		allowed := make(map[string]bool, len(current.People))
		for _, person := range current.People {
			allowed[person.ID] = true
		}
		for _, id := range input.Selected {
			if !allowed[id] {
				return errInput
			}
			delete(allowed, id)
		}
		_, err = tx.Exec(ctx, `INSERT INTO timesheet_scopes (tenant_key,app_id,selected,updated_by) VALUES ($1,$2,$3,$4)
			ON CONFLICT(tenant_key,app_id) DO UPDATE SET selected=excluded.selected,updated_by=excluded.updated_by,
			version=timesheet_scopes.version+1,updated_at=clock_timestamp()`, actor.TenantKey, actor.AppID, input.Selected, actor.AccountID)
		if err != nil {
			return err
		}
		out, err = s.scope(ctx, tx, actor)
		return err
	})
	return out, err
}
