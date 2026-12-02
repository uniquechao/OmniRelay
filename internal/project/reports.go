package project

import (
	"context"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

type memberReport struct {
	Account string    `json:"account_id"`
	Person  string    `json:"person_name"`
	Date    string    `json:"work_date"`
	Note    string    `json:"note"`
	State   string    `json:"submission_state"`
	Version int64     `json:"version"`
	Updated time.Time `json:"updated_at"`
}

func validReportDate(value string) bool {
	day, err := time.Parse(time.DateOnly, value)
	return err == nil && day.Year() > 0 && day.Format(time.DateOnly) == value
}

func validReportRange(from, to string) bool {
	return (from == "" || validReportDate(from)) && (to == "" || validReportDate(to)) && (from == "" || to == "" || from <= to)
}

// Build one authorized report relation for the list and the briefing snapshot.
const authorizedReports = ` FROM (
    SELECT e.tenant_key,e.app_id,e.project_id,e.account_id,e.work_date,
        string_agg(e.work,E'\n\n' ORDER BY e.position) AS note,
        max(e.version) AS version,max(e.updated_at) AS updated_at,
        CASE WHEN bool_and(e.status='historical') THEN to_jsonb(max(e.version))
            ELSE jsonb_agg(jsonb_build_array(e.id,e.version) ORDER BY e.position) END AS entries
    FROM timesheet_entries e
    WHERE (e.tenant_key,e.app_id,e.project_id)=($1,$2,$3) AND e.status<>'draft'
    GROUP BY e.tenant_key,e.app_id,e.project_id,e.account_id,e.work_date
    ) r
	JOIN project_members m USING (tenant_key,app_id,project_id,account_id)
	JOIN accounts a ON (a.tenant_key,a.app_id,a.id)=(m.tenant_key,m.app_id,m.account_id)
	WHERE (r.tenant_key,r.app_id,r.project_id)=($1,$2,$3) AND m.role<>'revoked' AND a.active
	AND (r.account_id=$4 OR $5::boolean)
	AND (nullif($6,'') IS NULL OR r.work_date >= nullif($6,'')::date)
	AND (nullif($7,'') IS NULL OR r.work_date <= nullif($7,'')::date)
	AND strpos(lower(coalesce(a.name,'')||' '||r.note),lower($8))>0`

const reportRevision = `md5(coalesce(string_agg(jsonb_build_array(r.account_id,r.work_date,r.entries)::text,',' ORDER BY r.work_date,r.account_id),''))`

func (s *Service) reportArgs(ctx context.Context, actor identity.Principal, id, from, to, search string) ([]any, bool, error) {
	if !validReportRange(from, to) {
		return nil, false, errInput
	}
	manage, err := s.allowed(ctx, actor, "project.delegate", id)
	return scope(actor, id).args(actor.AccountID, manage, from, to, search), manage, err
}

func (s *Service) reports(ctx context.Context, actor identity.Principal, id string, query url.Values) (panelView, error) {
	page, size, err := panelPagination(query)
	if err != nil {
		return panelView{}, err
	}
	args, manage, err := s.reportArgs(ctx, actor, id, query.Get("date_from"), query.Get("date_to"), query.Get("q"))
	if err != nil {
		return panelView{}, err
	}
	items := []memberReport{}
	var total int
	var revision string
	err = s.withReportSnapshot(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT count(*),"+reportRevision+authorizedReports, args...).Scan(&total, &revision); err != nil {
			return err
		}
		if expected := query.Get("revision"); expected != "" && expected != revision {
			return errConflict
		}
		rows, err := tx.Query(ctx, `SELECT r.account_id,coalesce(nullif(a.name,''),m.member_id),
			r.work_date::text,r.note,'submitted',r.version,r.updated_at`+authorizedReports+
			" ORDER BY r.work_date DESC,r.account_id LIMIT $9 OFFSET $10", append(args, size, (page-1)*size)...)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, pgx.RowToStructByPos[memberReport])
		return err
	})
	if err != nil {
		return panelView{}, err
	}
	if manage {
		if err := s.require(ctx, actor, "project.delegate", id); err != nil {
			return panelView{}, err
		}
	}
	return listPanel(id, "reports", items, total, map[string]any{"revision": revision}), nil
}

func (s *Service) submissionCount(ctx context.Context, actor identity.Principal, id, date string) (int, string, error) {
	args, manage, err := s.reportArgs(ctx, actor, id, date, date, "")
	if err != nil {
		return 0, "", err
	}
	var count int
	var revision string
	err = s.pool.QueryRow(ctx, "SELECT count(*),"+reportRevision+authorizedReports, args...).Scan(&count, &revision)
	if err != nil {
		return 0, "", err
	}
	if count == 0 {
		return 0, "", errUnavailable
	}
	if manage {
		if err := s.require(ctx, actor, "project.delegate", id); err != nil {
			return 0, "", err
		}
	}
	return count, "local:" + revision, nil
}
