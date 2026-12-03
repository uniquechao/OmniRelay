package timesheet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/chat"
	"github.com/uniquechao/OmniRelay/internal/identity"
	"github.com/uniquechao/OmniRelay/migrations"
)

func fixture(t *testing.T) (*Service, identity.Principal, identity.Principal, identity.Principal) {
	t.Helper()
	dsn := os.Getenv("OMNIRELAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	control, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Close)
	name := "timesheet_" + time.Now().Format("150405000000000")
	if _, err = control.Exec(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = control.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = name
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err = migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(ctx, `INSERT INTO accounts(id,tenant_key,app_id,open_id,name) VALUES
		('admin','tenant','app','ou_admin','管理员'),('manager','tenant','app','ou_manager','经理'),('member','tenant','app','ou_member','成员'),
		('outsider','other','app','ou_outsider','外部'),('remind','tenant','app','ou_remind','提醒成员');
		INSERT INTO role_grants(tenant_key,app_id,account_id,role,source) VALUES ('tenant','app','admin','system_admin','bootstrap');
		INSERT INTO project_profiles(tenant_key,app_id,project_id,name,status,version) VALUES
		('tenant','app','alpha','甲项目','active',1),('tenant','app','beta','乙项目','active',1),('tenant','app','archived','归档项目','archived',1);
		INSERT INTO project_members(tenant_key,app_id,project_id,account_id,member_id,role) VALUES
		('tenant','app','alpha','manager','m','manager'),('tenant','app','alpha','member','u','member'),
		('tenant','app','beta','member','u','member'),('tenant','app','archived','member','u','member');`)
	if err != nil {
		t.Fatal(err)
	}
	roles := access.New(db, "tenant", "app")
	s, err := New(db, roles, `{"2026-12-01":false,"2026-12-05":true}`)
	if err != nil {
		t.Fatal(err)
	}
	now, _ := time.Parse(time.RFC3339, "2026-12-05T19:00:00+08:00")
	s.now = func() time.Time { return now }
	principal := func(id, name string) identity.Principal {
		return identity.Principal{AccountID: id, TenantKey: "tenant", AppID: "app", OpenID: "ou_" + id, Name: name}
	}
	return s, principal("admin", "管理员"), principal("manager", "经理"), principal("member", "成员")
}

func TestTimesheetLifecycleAndReviewBoundaries(t *testing.T) {
	s, admin, manager, member := fixture(t)
	ctx := t.Context()
	_, err := s.updateScope(ctx, manager, scopeUpdate{Selected: []string{"member"}})
	if !errors.Is(err, errForbidden) {
		t.Fatalf("manager scope change: %v", err)
	}
	_, err = s.updateScope(ctx, admin, scopeUpdate{Selected: []string{"outsider"}})
	if !errors.Is(err, errInput) {
		t.Fatalf("cross-tenant scope change: %v", err)
	}
	scope, err := s.updateScope(ctx, admin, scopeUpdate{Selected: []string{"member"}})
	if err != nil || scope.Version != 1 || len(scope.People) != 4 {
		t.Fatalf("scope: %+v %v", scope, err)
	}

	input := submission{Day: "2026-12-02", Channel: "feishu", Entries: []draft{{"alpha", 400, "**完成**", "明天验收"}, {"beta", 400, "联调", "反馈"}}}
	bad := input
	bad.Day = "2026-12-01"
	if _, err = s.saveReport(ctx, member, bad, true); !errors.Is(err, errExempt) {
		t.Fatalf("holiday: %v", err)
	}
	if _, err = s.saveReport(ctx, manager, input, true); !errors.Is(err, errExempt) {
		t.Fatalf("exempt user: %v", err)
	}
	bad = input
	bad.Entries = []draft{{"archived", 400, "内容", "计划"}}
	if _, err = s.saveReport(ctx, member, bad, true); !errors.Is(err, errForbidden) {
		t.Fatalf("archived choice: %v", err)
	}
	bad.Entries = []draft{{"alpha", 401, "a", "b"}, {"beta", 400, "c", "d"}}
	if _, err = s.saveReport(ctx, member, bad, true); !errors.Is(err, errCapacity) {
		t.Fatalf("over capacity: %v", err)
	}
	out, err := s.saveReport(ctx, member, input, false)
	if err != nil || out.Status != "draft" || out.Preferred != "beta" || len(out.Projects) != 2 {
		t.Fatalf("draft %+v %v", out, err)
	}
	input.Version = out.Version
	out, err = s.saveReport(ctx, member, input, true)
	if err != nil || out.Status != "pending" || out.Channel != "飞书 H5" {
		t.Fatalf("submit %+v %v", out, err)
	}
	if _, err = s.saveReport(ctx, member, input, true); !errors.Is(err, errConflict) {
		t.Fatalf("repeat submit: %v", err)
	}
	alpha, beta := out.Entries[0].ID, out.Entries[1].ID
	request := decision{Project: "alpha", Start: input.Day, End: input.Day, Action: "approved", Targets: []target{{alpha, 1}, {beta, 1}}}
	if _, err = s.decide(ctx, manager, request); !errors.Is(err, errForbidden) {
		t.Fatalf("mixed project batch: %v", err)
	}
	request.Targets = []target{{alpha, 1}}
	if _, err = s.decide(ctx, member, request); !errors.Is(err, errForbidden) {
		t.Fatalf("member approval: %v", err)
	}
	request.Project = "beta"
	request.Targets = []target{{beta, 1}}
	if _, err = s.decide(ctx, manager, request); !errors.Is(err, errForbidden) {
		t.Fatalf("manager cross project: %v", err)
	}
	if n, err := s.decide(ctx, admin, request); err != nil || n != 1 {
		t.Fatalf("admin delegation: %d %v", n, err)
	}
	request.Project = "alpha"
	request.Targets = []target{{alpha, 1}}
	request.Action = "rejected"
	request.Text = "补充验收明细"
	if n, err := s.decide(ctx, manager, request); err != nil || n != 1 {
		t.Fatalf("rejection: %d %v", n, err)
	}
	if _, err = s.decide(ctx, manager, request); !errors.Is(err, errConflict) {
		t.Fatalf("stale decision: %v", err)
	}
	fix := correction{Day: input.Day, Version: out.Version, ID: alpha, draft: draft{"alpha", 401, "已补充", "继续"}}
	if _, err = s.correct(ctx, member, fix); !errors.Is(err, errCapacity) {
		t.Fatalf("correction budget: %v", err)
	}
	fix.Units = 400
	out, err = s.correct(ctx, member, fix)
	if err != nil || out.Status != "pending" || out.Entries[1].Status != "approved" {
		t.Fatalf("correct %+v %v", out, err)
	}
	if e := out.Entries[0].Events[0]; e.Role != "项目经理" || e.Actor != "经理" || e.Text != "补充验收明细" {
		t.Fatalf("manager event: %+v", e)
	}
	if e := out.Entries[1].Events[0]; e.Role != "系统管理员" || e.Actor != "管理员" {
		t.Fatalf("admin event: %+v", e)
	}
	window, _ := parseRange("alpha", "2026-11-30", "2026-12-06")
	err = s.read(ctx, func(tx pgx.Tx) error {
		page, err := s.reviewEntries(ctx, tx, manager, window, paging{Status: "pending", Sort: "member", Direction: "asc", Limit: 10})
		if err != nil || page.Total != 1 || page.Items[0].Version != 3 {
			t.Fatalf("review page: %+v %v", page, err)
		}
		totals, err := s.totals(ctx, tx, manager, window)
		if err != nil || totals.PeriodPending != 400 || totals.Approved != 0 {
			t.Fatalf("totals %+v %v", totals, err)
		}
		projects, err := s.projects(ctx, tx, manager, true)
		if err != nil || len(projects) != 1 || !projects[0].Pending {
			t.Fatalf("pending dot: %+v %v", projects, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request.Start = "2026-11-30"
	request.End = "2026-12-06"
	request.Targets = nil
	request.Action = "approved"
	request.Period = true
	if n, err := s.decide(ctx, manager, request); err != nil || n != 1 {
		t.Fatalf("period decision: %d %v", n, err)
	}
}

func TestProjectEntriesHTTPKeepsSubmissionsVisibleAndScoped(t *testing.T) {
	s, admin, manager, member := fixture(t)
	_, err := s.DB.Exec(t.Context(), `INSERT INTO timesheet_reports
		(tenant_key,app_id,account_id,work_date,channel,submitted_at)
		VALUES ('tenant','app','manager','2026-12-02','web',now()),
			('tenant','app','member','2026-12-02','web',now());
		INSERT INTO timesheet_entries (tenant_key,app_id,account_id,work_date,position,project_id,units,work,plan,status)
		VALUES ('tenant','app','manager','2026-12-02',0,'alpha',400,'经理验收材料','明日跟进','approved'),
			('tenant','app','member','2026-12-02',0,'alpha',400,'成员验收材料','明日跟进','pending');`)
	if err != nil {
		t.Fatal(err)
	}
	get := func(actor identity.Principal, path string, dest any) {
		t.Helper()
		mux := http.NewServeMux()
		s.Register(mux, func(http.ResponseWriter, *http.Request, identity.SessionPolicy) (identity.Principal, bool) {
			return actor, true
		})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/timesheets"+path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", actor.AccountID, path, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), dest); err != nil {
			t.Fatal(err)
		}
	}
	const entries = "/project-entries?status=all&sort=date&dir=desc&offset=0&limit=10"
	const date = "&project=alpha&start=2026-12-02&end=2026-12-02"
	var page reviewPage
	get(member, entries+date, &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Work != "成员验收材料" || page.Items[0].Reviewable {
		t.Fatalf("member submission isolation: %+v", page)
	}
	get(manager, entries+date, &page)
	if page.Total != 2 || len(page.Items) != 2 || !page.Items[0].Reviewable || !page.Items[1].Reviewable {
		t.Fatalf("workday submissions: %+v", page)
	}
	s.off = append(s.off, "2026-12-02")
	for _, actor := range []identity.Principal{manager, admin} {
		get(actor, entries+date, &page)
		if page.Total != 2 || len(page.Items) != 2 || page.Items[0].Reviewable || page.Items[1].Reviewable {
			t.Fatalf("%s off-day submissions: %+v", actor.AccountID, page)
		}
		var summary totals
		get(actor, "/review/totals?"+date[1:], &summary)
		if summary != (totals{}) {
			t.Fatalf("%s off-day totals: %+v", actor.AccountID, summary)
		}
	}
	_, err = s.decide(t.Context(), manager, decision{
		Project: "alpha", Start: "2026-12-02", End: "2026-12-02",
		Action: "comment", Text: "休息日只读", Targets: []target{{page.Items[0].ID, page.Items[0].Version}},
	})
	if !errors.Is(err, errForbidden) {
		t.Fatalf("off-day review: %v", err)
	}
	const otherDate = "&project=alpha&start=2026-12-05&end=2026-12-05"
	get(manager, entries+otherDate+"&q=验收材料", &page)
	if page.Total != 2 || len(page.Items) != 2 || page.Items[0].Reviewable || page.Items[1].Day != "2026-12-02" {
		t.Fatalf("cross-date text search: %+v", page)
	}
	get(manager, entries+otherDate+"&q=经理", &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Work != "经理验收材料" {
		t.Fatalf("author search: %+v", page)
	}
	get(member, entries+otherDate+"&q=经理", &page)
	if page.Total != 0 || len(page.Items) != 0 {
		t.Fatalf("member search disclosed another author: %+v", page)
	}
}

func TestProjectEntriesKeepHistoricalReportsReadOnlyAndScoped(t *testing.T) {
	s, admin, manager, member := fixture(t)
	ctx := t.Context()
	_, err := s.DB.Exec(ctx, `INSERT INTO timesheet_reports
		(tenant_key,app_id,account_id,work_date,channel,submitted_at)
		VALUES ('tenant','app','manager','2026-12-01','legacy',now()),
			('tenant','app','member','2026-12-01','legacy',now());
		INSERT INTO timesheet_entries (tenant_key,app_id,account_id,work_date,position,project_id,units,work,plan,status)
		VALUES ('tenant','app','manager','2026-12-01',0,'alpha',0,'经理的历史日报','','historical'),
			('tenant','app','member','2026-12-01',0,'alpha',0,'成员的历史日报','','historical');`)
	if err != nil {
		t.Fatal(err)
	}
	window, err := parseRange("alpha", "2026-12-01", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	var historical target
	if err := s.read(ctx, func(tx pgx.Tx) error {
		page := paging{Status: "all", Sort: "member", Direction: "asc", Limit: 10, ProjectView: true}
		for _, actor := range []identity.Principal{admin, manager, member} {
			wantReview := actor.AccountID != member.AccountID
			wantCount := 2
			if !wantReview {
				wantCount = 1
			}
			got, err := s.reviewEntries(ctx, tx, actor, window, page)
			if err != nil || got.Total != wantCount || len(got.Items) != wantCount || got.CanReview != wantReview {
				t.Fatalf("%s project entries: %+v %v", actor.AccountID, got, err)
			}
			if !wantReview {
				if got.Items[0].Work != "成员的历史日报" {
					t.Fatalf("member read another person's report: %+v", got)
				}
				historical = target{got.Items[0].ID, got.Items[0].Version}
			}
		}
		otherProject := window
		otherProject.Project = "beta"
		if _, err := s.reviewEntries(ctx, tx, manager, otherProject, page); !errors.Is(err, errForbidden) {
			t.Fatalf("manager read an unrelated project: %v", err)
		}
		searchWindow, err := parseRange("alpha", "2026-12-05", "2026-12-05")
		if err != nil {
			return err
		}
		page.Search = "历史日报"
		found, err := s.reviewEntries(ctx, tx, manager, searchWindow, page)
		if err != nil || found.Total != 2 || len(found.Items) != 2 || found.Items[0].Reviewable {
			t.Fatalf("cross-date legacy search: %+v %v", found, err)
		}
		page.Search = ""
		page.ProjectView = false
		got, err := s.reviewEntries(ctx, tx, manager, window, page)
		if err != nil || got.Total != 0 {
			t.Fatalf("historical reports in global review: %+v %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.decide(ctx, manager, decision{
		Project: "alpha", Start: "2026-12-01", End: "2026-12-01",
		Action: "comment", Text: "历史日报应保持只读", Targets: []target{historical},
	})
	if !errors.Is(err, errForbidden) {
		t.Fatalf("manager wrote to a historical report: %v", err)
	}
}

func TestReminderSendsOnceOnMakeupDay(t *testing.T) {
	s, admin, _, member := fixture(t)
	ctx := t.Context()
	_, err := s.updateScope(ctx, admin, scopeUpdate{Selected: []string{"member", "remind"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.saveReport(ctx, member, submission{Day: "2026-12-05", Channel: "web", Entries: []draft{{"alpha", 200, "完成", "验收"}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	w := Reminders{Service: s, Tenant: "tenant", App: "app", Origin: "https://fixture.test",
		Bot: func(context.Context) (string, error) { return "ou_bot", nil },
		Send: func(_ context.Context, recipient, bot, body, request string) chat.DeliveryResult {
			count++
			if recipient != "ou_remind" || bot != "ou_bot" || !validID(request) || !strings.Contains(body, "https://fixture.test/#/timesheets/h5?day=2026-12-05") {
				t.Errorf("wrong delivery %q %q %q", recipient, body, request)
			}
			return chat.DeliveryResult{State: "success"}
		}}
	for range 2 {
		if err = w.pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if count != 1 {
		t.Fatalf("sent %d cards", count)
	}
	var status string
	if err = s.DB.QueryRow(ctx, `SELECT status FROM timesheet_reminders WHERE account_id='remind'`).Scan(&status); err != nil || status != "sent" {
		t.Fatalf("delivery receipt %q %v", status, err)
	}
}

func TestBusinessCalendarDefaultsAndOverrides(t *testing.T) {
	s, err := New(nil, nil, `{"2026-12-02":false,"2027-01-01":true}`)
	if err != nil {
		t.Fatal(err)
	}
	for day, want := range map[string]bool{
		"2026-02-16": false, "2026-02-14": true, "2026-12-02": false, "2026-12-03": true, "2026-12-06": false,
		"2027-01-01": true, "2027-02-05": false, "2027-01-31": true, "2027-05-08": true,
	} {
		date, err := parseDay(day)
		if err != nil || s.workday(date) != want {
			t.Errorf("%s: workday=%v, want %v", day, s.workday(date), want)
		}
	}
}
