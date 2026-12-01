package access

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

type LocalProjects struct{ Pool *pgxpool.Pool }

func (l LocalProjects) ResolveProjectAccess(ctx context.Context, p identity.Principal, id string) (ProjectAccess, error) {
	return localProjectGrant(ctx, l.Pool, p, id)
}

// VisibleProjectsSQL scopes the project registry to a verified, active account.
// Membership fields are NULL when access comes solely from the organization role.
// Parameters are tenant, app, account ID and Open ID.
const VisibleProjectsSQL = `SELECT c.tenant_key, c.app_id, c.project_id, c.short_code, m.role, m.member_id, m.generation, m.followed, admin.is_admin
    FROM project_short_codes c
    JOIN accounts a ON (a.tenant_key,a.app_id)=(c.tenant_key,c.app_id)
    CROSS JOIN LATERAL (SELECT EXISTS(SELECT FROM role_grants g
        WHERE (g.tenant_key,g.app_id,g.account_id)=(a.tenant_key,a.app_id,a.id)
        AND g.role='system_admin' AND g.project_id IS NULL AND g.revoked_at IS NULL) AS is_admin) admin
    LEFT JOIN project_members m ON (m.tenant_key,m.app_id,m.project_id,m.account_id)=(c.tenant_key,c.app_id,c.project_id,a.id)
        AND m.role<>'revoked'
    WHERE (a.tenant_key,a.app_id,a.id)=($1,$2,$3) AND a.active AND a.open_id IS NOT DISTINCT FROM nullif($4,'')
        AND (admin.is_admin OR m.account_id IS NOT NULL)`

func localProjectGrant(ctx context.Context, db queryer, p identity.Principal, id string) (ProjectAccess, error) {
	var g ProjectAccess
	var role string
	err := db.QueryRow(ctx, `SELECT coalesce(c.member_id,''),coalesce(c.role,''),coalesce(c.generation,''),c.is_admin,
        EXISTS(SELECT FROM role_grants g WHERE
            (g.tenant_key,g.app_id,g.project_id,g.account_id,g.membership_generation)=(c.tenant_key,c.app_id,c.project_id,$3,c.generation)
            AND g.role='project_admin' AND g.revoked_at IS NULL)
        FROM (`+VisibleProjectsSQL+`) c WHERE c.project_id=$5`,
		p.TenantKey, p.AppID, p.AccountID, p.OpenID, id).Scan(&g.MemberID, &role, &g.MembershipGeneration, &g.SystemAdmin, &g.CanAssign)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProjectAccess{}, nil
	}
	if err != nil {
		return ProjectAccess{}, err
	}
	g.Member = role != ""
	g.Manager = role == "manager"
	g.CanAssign = g.SystemAdmin || g.CanAssign || g.Manager || role == "editor"
	g.CanComment = g.CanAssign || role != "reader"
	g.CanUpdateOwn = g.CanComment
	return g, nil
}
func (l LocalProjects) HasProjectAccess(ctx context.Context, p identity.Principal) (bool, error) {
	var found bool
	err := l.Pool.QueryRow(ctx, "SELECT EXISTS("+VisibleProjectsSQL+")", p.TenantKey, p.AppID, p.AccountID, p.OpenID).Scan(&found)
	return found, err
}
