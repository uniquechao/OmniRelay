package group

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/project"
	"github.com/uniquechao/OmniRelay/internal/routing"
)

func TestGroupBriefRequiresThisWorksBusinessReferences(t *testing.T) {
	g := newGate(t)
	w := work{Plan: routing.Plan{
		Mode: "draft", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "group"},
		EvidencePeriod: &routing.EvidencePeriod{From: "2026-11-16", To: "2026-11-22"},
		Actions:        []routing.PlannedAction{{Tool: "briefing_save"}},
	}}
	w.Work = g.projectMention("business-facts", "起草本周简报")
	other := g.projectMention("other-facts", "另一轮工作")
	record := func(id, tool, page string) {
		t.Helper()
		refs := groupBriefReferences(tool, json.RawMessage(page))
		g.sql(`INSERT INTO agent_project_tool_reads(work_id,tool,fingerprint,args,digest,citations)
VALUES($1,$2,'first-page','{}','read-digest',$3)`, id, tool, refs)
	}
	record(other, groupBoardRead, `{"snapshot":[{"task_code":"OTH-T001"}]}`)
	record(w.Work, groupBoardRead, `{"snapshot":[{"task_code":"PMX-T007"}],"period_changes":[{"title_at_cutoff":"模具复核"}]}`)
	record(w.Work, project.GroupMessageRead, `{"items":[
{"id":"human-and-request","provenance":"project_agent_request","text":"三号线扭矩复检已通过，能再查下备件排期吗？"},
{"id":"bot-only","provenance":"project_agent_reply","text":"之前的机器人说备件已到货。"}]}`)
	const input = `{"facts":[
{"source":"task","ref":"PMX-T007","text":"光栅校准已结单。"},
{"source":"task","ref":"模具复核","text":"模具复核仍受阻。"},
{"source":"message","ref":"human-and-request","text":"三号线扭矩复检已通过。"},
{"source":"message","ref":"human-and-request","text":"三号线扭矩复检已通过。"},
{"source":"message","ref":"bot-only","text":"备件已到货。"},
{"source":"task","ref":"OTH-T001","text":"另一轮读取的任务。"},
{"source":"message","ref":"PMX-T007","text":"来源种类不匹配。"}]}`
	if err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
		got, valid, err := g.groupBriefText(g.ctx, tx, w, input)
		if err != nil {
			return err
		}
		want := "# 项目简报（2026-11-16 至 2026-11-22）\n\n光栅校准已结单。\n模具复核仍受阻。\n三号线扭矩复检已通过。"
		if !valid || got != want {
			t.Fatalf("grounded brief: %q / valid=%t", got, valid)
		}
		got, valid, err = g.groupBriefText(g.ctx, tx, w, `{"facts":[]}`)
		if err != nil {
			return err
		}
		_, body, hasTitle := strings.Cut(got, "\n\n")
		if !valid || !hasTitle || body != "在已查阅的资料中，未找到本期可核实的项目进展。" {
			t.Fatalf("empty facts: %q / valid=%t", got, valid)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	noReads := g.projectMention("no-reads", "缺少可核实资料")
	for _, tc := range []struct{ id, input string }{
		{w.Work, "上周进展良好。"}, {w.Work, `{"facts":null}`},
		{w.Work, `{"facts":[{"source":"message","ref":"bot-only","text":"备件已到货。"}]}`},
		{noReads, `{"facts":[]}`},
	} {
		request := w
		request.Work = tc.id
		err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
			got, err := g.publishDraft(g.ctx, tx, request, tc.input)
			if err != nil {
				return err
			}
			var saved bool
			if err := tx.QueryRow(g.ctx, "SELECT proposal_items IS NOT NULL FROM agent_group_work WHERE id=$1", tc.id).Scan(&saved); err != nil {
				return err
			}
			if saved || strings.HasPrefix(got, "#") || strings.Contains(got, "备件已到货") {
				t.Fatalf("unverified draft became confirmable: %q / saved=%t", got, saved)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
