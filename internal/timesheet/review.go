package timesheet

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

var uuid = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)

func validID(id string) bool { return uuid.MatchString(id) }

type reviewRange struct {
	Project    string
	Start, End time.Time
}

func parseRange(project, start, end string) (reviewRange, error) {
	a, err1 := parseDay(start)
	b, err2 := parseDay(end)
	if !identity.ValidProjectID(project) || err1 != nil || err2 != nil || (a != b && (a.Weekday() != time.Monday || a.AddDate(0, 0, 6) != b)) {
		return reviewRange{}, errInput
	}
	return reviewRange{project, a, b}, nil
}

func projectRole(ctx context.Context, db queryer, actor identity.Principal, project string) (string, error) {
	var role string
	err := db.QueryRow(ctx, `SELECT CASE WHEN c.is_admin THEN 'system_admin' WHEN c.role='manager' THEN 'manager' ELSE 'member' END FROM (`+access.VisibleProjectsSQL+`) c
		WHERE c.project_id=$5`, append(actorArgs(actor), project)...).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errForbidden
	}
	return role, err
}

// Only a current formal project manager or a system administrator may review.
func reviewRole(ctx context.Context, db queryer, actor identity.Principal, project string) (string, error) {
	role, err := projectRole(ctx, db, actor, project)
	if role == "member" {
		return "", errForbidden
	}
	return role, err
}

const reviewWorkday = `(e.work_date::text=ANY($4::text[]) OR (extract(isodow FROM e.work_date)<6 AND e.work_date::text<>ALL($5::text[])))`
const reviewScope = ` WHERE e.tenant_key=$1 AND e.app_id=$2 AND e.project_id=$3`

const submittedEntry = `e.status IN ('pending','approved','rejected')`
const reviewFilter = reviewScope + ` AND ` + submittedEntry + ` AND ` + reviewWorkday

func (s *Service) reviewArgs(actor identity.Principal, window reviewRange) []any {
	return []any{actor.TenantKey, actor.AppID, window.Project, s.on, s.off, window.Start, window.End}
}

type totals struct {
	Approved       int64 `json:"approved"`
	PeriodApproved int64 `json:"period_approved"`
	PeriodPending  int64 `json:"period_pending"`
}

func (s *Service) totals(ctx context.Context, tx pgx.Tx, actor identity.Principal, range_ reviewRange) (totals, error) {
	out := totals{}
	if _, err := reviewRole(ctx, tx, actor, range_.Project); err != nil {
		return out, err
	}
	err := tx.QueryRow(ctx, `SELECT
		coalesce(sum(units) FILTER (WHERE status='approved'),0),
		coalesce(sum(units) FILTER (WHERE status='approved' AND work_date BETWEEN $6 AND $7),0),
		coalesce(sum(units) FILTER (WHERE status='pending' AND work_date BETWEEN $6 AND $7),0)
		FROM timesheet_entries e`+reviewFilter, s.reviewArgs(actor, range_)...).Scan(&out.Approved, &out.PeriodApproved, &out.PeriodPending)
	return out, err
}

type reviewRow struct {
	entry
	Day        string `json:"day"`
	Person     string `json:"person"`
	Version    int64  `json:"version"`
	Reviewable bool   `json:"reviewable"`
}
type reviewPage struct {
	Items     []reviewRow `json:"items"`
	Total     int         `json:"total"`
	CanReview bool        `json:"can_review"`
}
type paging struct {
	Status, Sort, Direction string
	Offset, Limit           int
	ProjectView             bool
	Search                  string
}

func (s *Service) reviewEntries(ctx context.Context, tx pgx.Tx, actor identity.Principal, window reviewRange, page paging) (reviewPage, error) {
	out := reviewPage{Items: []reviewRow{}}
	role, err := projectRole(ctx, tx, actor, window.Project)
	if err != nil {
		return out, err
	}
	out.CanReview = role != "member"
	if !page.ProjectView && !out.CanReview {
		return out, errForbidden
	}
	field := map[string]string{"date": "e.work_date", "member": "a.name"}[page.Sort]
	if field == "" || (page.Direction != "asc" && page.Direction != "desc") ||
		!slices.Contains([]string{"all", "pending", "approved", "rejected"}, page.Status) {
		return out, errInput
	}
	const windowFilter = ` AND e.work_date BETWEEN $6 AND $7 AND ($8='all' OR e.status=$8)`
	filter := reviewFilter + windowFilter
	eligible := "true"
	args := append(s.reviewArgs(actor, window), page.Status)
	if page.ProjectView {
		eligible = `($10 AND $11='' AND ` + submittedEntry + ` AND ` + reviewWorkday + `)`
		filter = reviewScope + `
			AND ($11<>'' OR e.work_date BETWEEN $6 AND $7) AND ($8='all' OR e.status=$8)
			AND (` + submittedEntry + ` OR e.status='historical')
			AND strpos(lower(coalesce(nullif(a.name,''),a.id)||' '||e.work),lower($11))>0
			AND (e.account_id=$9 OR ($10 AND (e.status<>'historical' OR EXISTS(
				SELECT FROM project_members m JOIN accounts author
				ON (author.tenant_key,author.app_id,author.id)=(m.tenant_key,m.app_id,m.account_id)
				WHERE (m.tenant_key,m.app_id,m.project_id,m.account_id)=(e.tenant_key,e.app_id,e.project_id,e.account_id)
				AND m.role<>'revoked' AND author.active))))`
		args = append(args, actor.AccountID, out.CanReview, page.Search)
	}
	const authorJoin = ` JOIN accounts a ON (a.tenant_key,a.app_id,a.id)=(e.tenant_key,e.app_id,e.account_id)`
	visible := entryJoin + authorJoin + filter
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT `+eligible+visible+`) AS visible_entries`, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	limit := fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(args)+1, len(args)+2)
	rows, err := tx.Query(ctx, `SELECT `+entryColumns+`, e.work_date::text,coalesce(nullif(a.name,''),a.id),e.version,`+eligible+visible+
		` ORDER BY `+field+" "+page.Direction+`,e.id`+limit, append(args, page.Limit, page.Offset)...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var row reviewRow
		if err = scanEntry(rows, &row.entry, &row.Day, &row.Person, &row.Version, &row.Reviewable); err != nil {
			rows.Close()
			return out, err
		}
		out.Items = append(out.Items, row)
	}
	return out, rows.Err()
}

type target struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}
type decision struct {
	Project string   `json:"project"`
	Start   string   `json:"start"`
	End     string   `json:"end"`
	Action  string   `json:"action"`
	Targets []target `json:"targets"`
	Text    string   `json:"text"`
	Period  bool     `json:"period"`
}

func (s *Service) decide(ctx context.Context, actor identity.Principal, input decision) (int, error) {
	window, err := parseRange(input.Project, input.Start, input.End)
	input.Text = strings.TrimSpace(input.Text)
	if err != nil || !slices.Contains([]string{"approved", "rejected", "comment"}, input.Action) ||
		(input.Action != "approved" && input.Text == "") || len([]rune(input.Text)) > 4000 ||
		(input.Period && (input.Action != "approved" || len(input.Targets) != 0)) ||
		(!input.Period && (len(input.Targets) == 0 || len(input.Targets) > 5000)) ||
		(input.Action == "comment" && len(input.Targets) != 1) {
		return 0, errInput
	}
	versions := map[string]int64{}
	for _, target := range input.Targets {
		if !validID(target.ID) || target.Version < 1 || versions[target.ID] != 0 {
			return 0, errInput
		}
		versions[target.ID] = target.Version
	}
	var count int
	err = s.Roles.WithOrganizationMutation(ctx, func(tx pgx.Tx) error {
		role, err := reviewRole(ctx, tx, actor, window.Project)
		if err != nil {
			return err
		}
		args := s.reviewArgs(actor, window)
		filter := reviewFilter + ` AND e.work_date BETWEEN $6 AND $7`
		if input.Period {
			filter += ` AND e.status='pending'`
		} else {
			ids := make([]string, 0, len(versions))
			for id := range versions {
				ids = append(ids, id)
			}
			filter += ` AND e.id=ANY($8::text[])`
			args = append(args, ids)
		}
		rows, err := tx.Query(ctx, `SELECT e.id,e.version,e.status FROM timesheet_entries e`+filter+` ORDER BY e.id FOR UPDATE`, args...)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, status string
			var version int64
			if err = rows.Scan(&id, &version, &status); err != nil {
				rows.Close()
				return err
			}
			if (!input.Period && versions[id] != version) || (input.Action != "comment" && status != "pending") {
				rows.Close()
				return errConflict
			}
			ids = append(ids, id)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if !input.Period && len(ids) != len(versions) {
			return errForbidden
		}
		if len(ids) == 0 {
			return nil
		}
		if _, err = tx.Exec(ctx, `UPDATE timesheet_entries SET status=CASE WHEN $2='comment' THEN status ELSE $2 END,
			version=version+1 WHERE id=ANY($1::text[])`, ids, input.Action); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO timesheet_review_events (entry_id,actor_id,actor_name,actor_role,kind,text)
			SELECT entry_id,$2,coalesce(nullif(a.name,''),a.id),$3,$4,$5 FROM unnest($1::text[]) AS entries(entry_id) CROSS JOIN accounts a WHERE a.id=$2`,
			ids, actor.AccountID, role, input.Action, input.Text)
		count = len(ids)
		return err
	})
	return count, err
}
