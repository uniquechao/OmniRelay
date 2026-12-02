// Package timesheet owns daily project hours and the review ledger.
package timesheet

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

const (
	maxUnits  = 800
	dayLayout = "2006-01-02"
)

var (
	errInput     = errors.New("请检查输入的日期、项目及工时内容。")
	errForbidden = errors.New("当前账号没有此操作权限。")
	errConflict  = errors.New("记录或权限已变化，请刷新后重试。")
	errExempt    = errors.New("所选日期无需填报或尚未到达。")
	errCapacity  = errors.New("当天累计不能超过 8 小时。")
	businessZone = time.FixedZone("Asia/Shanghai", 8*60*60)
)

type Service struct {
	DB    *pgxpool.Pool
	Roles *access.Service
	days  map[string]bool
	off   []string
	on    []string
	now   func() time.Time
}

func New(db *pgxpool.Pool, roles *access.Service, calendar string) (*Service, error) {
	s := &Service{DB: db, Roles: roles, now: time.Now, days: officialCalendar(), off: []string{}, on: []string{}}
	if calendar != "" {
		var overrides map[string]*bool
		if err := json.Unmarshal([]byte(calendar), &overrides); err != nil || overrides == nil || len(overrides) > 5000 {
			return nil, errors.New("OMNIRELAY_TIMESHEET_CALENDAR must be a JSON object mapping ISO dates to booleans")
		}
		for day, work := range overrides {
			if _, err := parseDay(day); err != nil || work == nil {
				return nil, errors.New("OMNIRELAY_TIMESHEET_CALENDAR contains an invalid date or workday value")
			}
			s.days[day] = *work
		}
	}
	for day, work := range s.days {
		if work {
			s.on = append(s.on, day)
		} else {
			s.off = append(s.off, day)
		}
	}
	return s, nil
}

func parseDay(day string) (time.Time, error) {
	date, err := time.Parse(dayLayout, day)
	if err != nil || date.Year() < 1900 || date.Year() > 9998 || date.Format(dayLayout) != day {
		return time.Time{}, errInput
	}
	return date, nil
}

func (s *Service) today() string { return s.now().In(businessZone).Format(dayLayout) }

func (s *Service) workday(day time.Time) bool {
	if value, ok := s.days[day.Format(dayLayout)]; ok {
		return value
	}
	return day.Weekday() != time.Saturday && day.Weekday() != time.Sunday
}

func actorArgs(actor identity.Principal) []any {
	return []any{actor.TenantKey, actor.AppID, actor.AccountID, actor.OpenID}
}

type queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type project struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Code    string `json:"code"`
	Pending bool   `json:"pending,omitempty"`
}

const projectCatalog = ` FROM (` + access.VisibleProjectsSQL + `) c
	LEFT JOIN project_profiles p USING (tenant_key,app_id,project_id)`

const workdaySQL = `(e.work_date::text=ANY($5::text[]) OR (extract(isodow FROM e.work_date)<6 AND e.work_date::text<>ALL($6::text[])))`

func (s *Service) projects(ctx context.Context, db queryer, actor identity.Principal, review bool) ([]project, error) {
	col := `false`
	filter := ` WHERE coalesce(p.status,'active')='active' AND (c.is_admin OR c.role IN ('manager','editor','member'))`
	args := actorArgs(actor)
	if review {
		col = `EXISTS(SELECT FROM timesheet_entries e WHERE (e.tenant_key,e.app_id,e.project_id)=(c.tenant_key,c.app_id,c.project_id)
			AND e.status='pending' AND ` + workdaySQL + `)`
		filter = ` WHERE c.is_admin OR c.role='manager'`
		args = append(args, s.on, s.off)
	}
	rows, err := db.Query(ctx, `SELECT c.project_id,coalesce(p.name,c.project_id),c.short_code,`+col+projectCatalog+filter+
		` ORDER BY lower(coalesce(p.name,c.project_id)),c.project_id`, args...)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[project])
	if items == nil {
		items = []project{}
	}
	return items, err
}

func (s *Service) read(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

func required(ctx context.Context, db queryer, actor identity.Principal) (bool, error) {
	var due bool
	err := db.QueryRow(ctx, `SELECT coalesce((SELECT $3=ANY(selected) FROM timesheet_scopes WHERE (tenant_key,app_id)=($1,$2)),false)`,
		actor.TenantKey, actor.AppID, actor.AccountID).Scan(&due)
	return due, err
}

type event struct {
	Kind  string    `json:"kind"`
	Actor string    `json:"actor"`
	Role  string    `json:"role"`
	Text  string    `json:"text"`
	At    time.Time `json:"at"`
}

type draft struct {
	ProjectID string `json:"project_id"`
	Units     int    `json:"units"`
	Work      string `json:"work"`
	Plan      string `json:"plan"`
}

type entry struct {
	ID string `json:"id"`
	draft
	ProjectName string  `json:"project_name"`
	Status      string  `json:"status"`
	Events      []event `json:"events"`
}

type report struct {
	Day       string    `json:"day"`
	Today     string    `json:"today"`
	Person    string    `json:"person"`
	Required  bool      `json:"required"`
	Workday   bool      `json:"workday"`
	Status    string    `json:"status"`
	Channel   string    `json:"channel"`
	Version   int64     `json:"version"`
	Entries   []entry   `json:"entries"`
	Preferred string    `json:"preferred"`
	Projects  []project `json:"projects"`
}

const eventsSQL = `coalesce((SELECT json_agg(json_build_object('kind',v.kind,'actor',v.actor_name,'role',
	CASE v.actor_role WHEN 'system_admin' THEN '系统管理员' ELSE '项目经理' END,
	'text',v.text,'at',v.created_at) ORDER BY v.id) FROM timesheet_review_events v WHERE v.entry_id=e.id),'[]'::json)`

const entryColumns = `e.id,e.project_id,e.units,e.work,e.plan,coalesce(p.name,e.project_id),e.status,` + eventsSQL
const entryJoin = ` FROM timesheet_entries e LEFT JOIN project_profiles p USING (tenant_key,app_id,project_id)`

func modelStatus(entries []entry, submitted bool) string {
	if !submitted {
		return "draft"
	}
	status := "approved"
	for _, line := range entries {
		if line.Status == "rejected" {
			return "rejected"
		}
		if line.Status == "pending" {
			status = "pending"
		}
	}
	return status
}

func scanEntry(row pgx.CollectableRow, line *entry, extra ...any) error {
	return row.Scan(append([]any{&line.ID, &line.ProjectID, &line.Units, &line.Work, &line.Plan,
		&line.ProjectName, &line.Status, &line.Events}, extra...)...)
}

func (s *Service) report(ctx context.Context, db queryer, actor identity.Principal, day time.Time) (report, error) {
	out := report{Day: day.Format(dayLayout), Today: s.today(), Person: actor.Name, Workday: s.workday(day), Status: "draft", Entries: []entry{}}
	var err error
	out.Required, err = required(ctx, db, actor)
	if err != nil {
		return out, err
	}
	out.Projects, err = s.projects(ctx, db, actor, false)
	if err != nil {
		return out, err
	}
	const owner = `tenant_key=$1 AND app_id=$2 AND account_id=$3`
	args := []any{actor.TenantKey, actor.AppID, actor.AccountID}
	err = db.QueryRow(ctx, `SELECT coalesce((SELECT project_id FROM timesheet_preferences WHERE `+owner+`),'')`, args...).Scan(&out.Preferred)
	if err != nil {
		return out, err
	}
	if !slices.ContainsFunc(out.Projects, func(p project) bool { return p.ID == out.Preferred }) {
		out.Preferred = ""
	}
	args = append(args, day)
	err = db.QueryRow(ctx, `SELECT version,coalesce(channel,'') FROM timesheet_reports WHERE `+owner+` AND work_date=$4`, args...).Scan(&out.Version, &out.Channel)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	rows, err := db.Query(ctx, `SELECT `+entryColumns+entryJoin+` WHERE (e.tenant_key,e.app_id,e.account_id,e.work_date)=($1,$2,$3,$4) ORDER BY e.position`, args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var line entry
		if err = scanEntry(rows, &line); err != nil {
			rows.Close()
			return out, err
		}
		out.Entries = append(out.Entries, line)
	}
	out.Status = modelStatus(out.Entries, out.Channel != "")
	switch out.Channel {
	case "web":
		out.Channel = "网页"
	case "feishu":
		out.Channel = "飞书 H5"
	case "legacy":
		out.Channel = "历史日报"
		out.Status = "historical"
	}
	return out, rows.Err()
}

func normalize(line *draft, submit bool) error {
	if submit {
		line.Work = strings.TrimSpace(line.Work)
		line.Plan = strings.TrimSpace(line.Plan)
	}
	if line.ProjectID != "" && !identity.ValidProjectID(line.ProjectID) ||
		line.Units < 0 || line.Units > maxUnits || len([]rune(line.Work)) > 10000 || len([]rune(line.Plan)) > 4000 {
		return errInput
	}
	if submit && (line.ProjectID == "" || line.Units == 0 || line.Work == "" || line.Plan == "") {
		return errInput
	}
	return nil
}
