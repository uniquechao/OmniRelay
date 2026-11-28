package group

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/uniquechao/OmniRelay/internal/routing"
)

func TestEvidencePeriodsUseLocalCalendarAndAdmissionDate(t *testing.T) {
	anchor := time.Date(2026, 11, 2, 1, 10, 0, 0, time.UTC)
	for _, tc := range []struct{ zone, kind, from, to string }{
		{"Asia/Shanghai", "last_week", "2026-10-26", "2026-11-01"},
		{"America/New_York", "last_week", "2026-10-19", "2026-10-25"},
		{"America/New_York", "this_week", "2026-10-26", "2026-11-01"},
		{"Asia/Shanghai", "this_week", "2026-11-02", "2026-11-02"},
		{"Asia/Shanghai", "yesterday", "2026-11-01", "2026-11-01"},
		{"America/New_York", "yesterday", "2026-10-31", "2026-10-31"},
		{"America/New_York", "today", "2026-11-01", "2026-11-01"},
		{"America/New_York", "day_before_yesterday", "2026-10-30", "2026-10-30"},
		{"America/New_York", "tomorrow", "2026-11-02", "2026-11-02"},
		{"America/New_York", "day_after_tomorrow", "2026-11-03", "2026-11-03"},
	} {
		p := routing.EvidencePeriod{Kind: tc.kind, Timezone: tc.zone}
		if err := resolveEvidenceDates(&p, anchor); err != nil || p.From != tc.from || p.To != tc.to {
			t.Fatalf("%s %s %+v %v", tc.zone, tc.kind, p, err)
		}
	}
	for _, tc := range []struct {
		from, to, evidence string
		ok                 bool
	}{
		{"2026-11-01", "2026-11-02", "本月头两天", true},
		{"2026-11-02", "2026-11-01", "本月头两天", false},
		{"2026-11-01", "2026-11-02", "不存在于当前请求", false},
	} {
		p := routing.Plan{Mode: "read", Intent: "project", EvidencePeriod: &routing.EvidencePeriod{Kind: "range", From: tc.from, To: tc.to, Evidence: tc.evidence}}
		if (p.Validate(routing.PlanRequest{Text: "请总结本月头两天的群内结论。"}) == nil) != tc.ok {
			t.Error(tc)
		}
	}
}
func TestYesterdayBindsAtOriginalGroupQuestion(t *testing.T) {
	g := newGate(t)
	const question = "总结本群昨天的讨论。"
	g.PlanIntent = func(_ context.Context, r routing.PlanRequest) (routing.Plan, error) {
		if r.BusinessDate != "2026-01-01" || r.BusinessTimezone != "Asia/Shanghai" {
			t.Fatalf("planner received a different project calendar: %+v", r)
		}
		return routing.Plan{Intent: "project", Mode: "read", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "group"}, EvidencePeriod: &routing.EvidencePeriod{Kind: "yesterday", Evidence: "昨天"}}, nil
	}
	id := g.projectMention("frozen-yesterday", question)
	g.sql("UPDATE agent_group_work SET group_asked_at='2026-01-01T00:01:00+08:00' WHERE id=$1", id)
	w, err := g.claim(g.ctx)
	if err != nil || w.Plan.EvidencePeriod == nil || w.Plan.EvidencePeriod.From != "2025-12-31" || w.Plan.EvidencePeriod.To != "2025-12-31" {
		t.Fatal(w.Plan.EvidencePeriod, err)
	}
	g.sql("UPDATE agent_group_work SET lease_until=NULL WHERE id=$1", id)
	retry, err := g.claim(g.ctx)
	if err != nil || retry.Plan.EvidencePeriod == nil || *retry.Plan.EvidencePeriod != *w.Plan.EvidencePeriod {
		t.Fatal(retry.Plan.EvidencePeriod, err)
	}
}
func TestSourcePeriodSurvivesRetryIndependentOfFilingDate(t *testing.T) {
	g := newGate(t)
	const question = "把此前一个自然周的所有会议结论存进本周简报，业务日期 2026-11-28。"
	g.PlanIntent = func(context.Context, routing.PlanRequest) (routing.Plan, error) {
		return routing.Plan{Intent: "project", Mode: "execute", GroupReply: &routing.GroupResponse{Kind: "answer"}, EvidencePeriod: &routing.EvidencePeriod{Kind: "last_week", Evidence: "此前一个自然周"}, Actions: []routing.PlannedAction{{Tool: "briefing_save", Evidence: question, Fields: map[string]string{"business_date": "2026-11-28"}, Generate: []string{"title", "body"}}}}, nil
	}
	id := g.projectMention("freeze-period", question)
	w, err := g.claim(g.ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := w.Plan.EvidencePeriod
	if p == nil || p.From == "" || p.To == "" || p.Timezone == "" || !strings.Contains(w.Prompt, p.From+" 到 "+p.To) || w.Plan.Actions[0].Fields["business_date"] != "2026-11-28" {
		t.Fatalf("unbound evidence window: %+v", w.Plan)
	}
	g.sql("UPDATE project_task_boards SET business_timezone='Pacific/Honolulu' WHERE project_id='north'")
	g.sql("UPDATE agent_group_work SET lease_until=NULL WHERE id=$1", id)
	w, err = g.claim(g.ctx)
	if err != nil || w.Plan.EvidencePeriod == nil || *w.Plan.EvidencePeriod != *p {
		t.Fatalf("retry changed evidence period: %+v %v", w.Plan, err)
	}
}
