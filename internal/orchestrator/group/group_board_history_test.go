package group

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/routing"
)

func TestGroupHistoricalBoardToolAndRecheck(t *testing.T) {
	g := newGate(t)
	g.PlanIntent = func(context.Context, routing.PlanRequest) (routing.Plan, error) {
		return routing.Plan{Mode: "read", Intent: "project", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "group"},
			EvidencePeriod: &routing.EvidencePeriod{Kind: "range", From: "2026-11-16", To: "2026-11-22", Evidence: "2026-11-16 至 2026-11-22"}}, nil
	}
	g.sql(`INSERT INTO feishu_bot_configs(tenant_key,app_id,credentials_generation,enabled) VALUES('tenant','app',1,true);
INSERT INTO feishu_chat_conversations(tenant_key,app_id,chat_id,kind) VALUES('tenant','app','group-north','group'),('tenant','app','side','group');
INSERT INTO project_relay_settings(tenant_key,app_id,project_id,timezone,local_time,version) VALUES('tenant','app','north','Asia/Shanghai','18:00',1);
INSERT INTO project_chat_links(tenant_key,app_id,project_id,chat_id) VALUES('tenant','app','north','group-north'),('tenant','app','north','side');
INSERT INTO project_chat_primary(tenant_key,app_id,project_id,chat_id,version) VALUES('tenant','app','north','group-north',1);
INSERT INTO project_task_boards(tenant_key,app_id,project_id) VALUES('tenant','app','north');
SELECT set_config('omnirelay.task_actor','alice',true);
INSERT INTO project_tasks(tenant_key,app_id,project_id,id,title,status,description,position) VALUES
 ('tenant','app','north','old','事后改名','done','私有技术说明',1),
 ('tenant','app','north','quiet','早已验收','done','私有技术说明',2),
 ('tenant','app','north','new','新工作','in_progress','私有技术说明',3),
 ('tenant','app','north','later','下周工作','blocked','私有技术说明',4),
 ('tenant','app','north','unknown','日期无法验证','todo','私有技术说明',5);
UPDATE project_tasks SET created_at='2026-11-02 10:00+08',updated_at='2026-11-25 10:00+08',completion_note='次周结果' WHERE id='old';
UPDATE project_tasks SET created_at='2026-11-02 10:00+08',updated_at='2026-11-10 10:00+08',completion_note='验收签字完成' WHERE id='quiet';
UPDATE project_tasks SET created_at='2026-11-17 10:00+08',updated_at='2026-11-17 10:00+08' WHERE id='new';
UPDATE project_tasks SET created_at='2026-11-23 00:00+08',updated_at='2026-11-23 00:00+08' WHERE id='later';
UPDATE project_tasks SET created_at=NULL,updated_at=NULL WHERE id='unknown';
INSERT INTO project_task_activity(tenant_key,app_id,project_id,task_id,kind,action,actor_id,actor_name,created_at,before_values,after_values)
SELECT 'tenant','app','north','old','change',action,'alice','小林',stamp::timestamptz,prev::jsonb,nxt::jsonb FROM (VALUES
 ('task.created','2026-11-02 10:00+08','{}','{"标题":"公开调度事项","状态":"待开始"}'),
 ('task.updated','2026-11-19 10:01+08','{"状态":"待开始"}','{"状态":"受阻","受阻原因":"缺工装支架","正文":"私有技术说明"}'),
 ('task.updated','2026-11-25 10:00+08','{"标题":"公开调度事项","状态":"受阻"}','{"标题":"事后改名","状态":"已完成"}')
) events(action,stamp,prev,nxt);`)
	wid := g.projectMention("history", "请汇总 2026-11-16 至 2026-11-22 的真实项目工作")
	w, err := g.claim(g.ctx)
	if err != nil || w.Work != wid {
		t.Fatal(w.Work, err)
	}
	c := ToolCall{Binding: w.Binding, Turn: 1}
	for _, bind := range []bool{true, false} {
		if _, err := g.useTurn(g.ctx, c, bind); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := g.projectTool(g.ctx, projectCall{ToolCall: c, Name: "task_board_get", Args: pmtools.Args{}})
	if err != nil {
		t.Fatal(err)
	}
	var result groupBoardResult
	if err = json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Total != 3 || result.ChangesTotal != 2 || result.Counts["已完成"] != 1 || result.Counts["受阻"] != 1 || result.Counts["进行中"] != 1 ||
		result.AsOf.Format(time.RFC3339) != "2026-11-22T23:59:59+08:00" {
		t.Fatalf("incorrect cutoff or history: %s", raw)
	}
	for _, hidden := range []string{"私有技术说明", "事后改名", "下周工作", "日期无法验证", "次周结果"} {
		if strings.Contains(string(raw), hidden) {
			t.Fatalf("leaked %s in %s", hidden, raw)
		}
	}
	for _, field := range []string{"缺工装支架", "验收签字完成"} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("missing formal fact %s", field)
		}
	}
	changes, _ := json.Marshal(result.Changes)
	if strings.Contains(string(changes), "早已验收") || !strings.Contains(string(changes), "公开调度事项") || !strings.Contains(string(changes), "新工作") {
		t.Fatal(string(changes))
	}
	recheck := func() error {
		return pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error { return g.checkToolReads(g.ctx, tx, w.Work, w.Actor, w.Scope.ProjectID) })
	}
	g.sql("UPDATE project_tasks SET title='又一次事后改名' WHERE id='old'")
	if err := recheck(); err != nil {
		t.Fatal("later changes invalidated verified historical evidence", err)
	}
	g.sql(`INSERT INTO agent_configurations(tenant_key,app_id,scope,role,name,persona,tools,enabled,version)
    VALUES('tenant','app','north','project-pm','项目 PM','',ARRAY['chat_search_messages'],true,1)`)
	if err := recheck(); !errors.Is(err, access.ErrForbidden) {
		t.Fatal("disabled board remained publishable", err)
	}
	g.sql(`UPDATE agent_configurations SET tools=NULL WHERE role='project-pm'`)
	g.sql(`UPDATE project_task_activity SET after_values='{"状态":"进行中"}' WHERE task_id='old' AND created_at='2026-11-19 10:01+08'`)
	if err := recheck(); !errors.Is(err, errToolReadStale) {
		t.Fatal("altered historical status", err)
	}
	var args pmtools.Args
	if err := g.DB.QueryRow(g.ctx, "SELECT args FROM agent_project_tool_reads WHERE work_id=$1 AND tool=$2", w.Work, groupBoardRead).Scan(&args); err != nil {
		t.Fatal(err)
	}
	// An unchanged day has an empty change stream and still has a verifiable board.
	args["date_from"] = json.RawMessage(`"2026-11-20"`)
	args["date_to"] = json.RawMessage(`"2026-11-20"`)
	if err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
		day, err := g.groupBoardHistory(g.ctx, tx, w.Actor, w.Scope.ProjectID, args)
		if err == nil && (day.ChangesTotal != 0 || len(day.Changes) != 0 || day.Total != 3) {
			t.Fatal("quiet snapshot", day)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	g.sql(`INSERT INTO project_sources(tenant_key,app_id,project_id,kind,id,chat_id,title,body) VALUES('tenant','app','north','message','m','side','','');
INSERT INTO project_task_sources VALUES('tenant','app','north','old','message','m');
INSERT INTO project_source_readers VALUES('tenant','app','north','message','m','alice');
INSERT INTO feishu_chat_messages(tenant_key,app_id,message_id,chat_id,sent_at,updated_at,search_text,visible_in_chat)
 VALUES('tenant','app','m','side','2026-11-19 17:00+08','2026-11-19 17:00+08','大家关注公开调度事项',true)`)
	args["chat_id"] = json.RawMessage(`"side"`)
	readSide := func() groupBoardResult {
		var out groupBoardResult
		err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
			var err error
			out, err = g.groupBoardHistory(g.ctx, tx, w.Actor, w.Scope.ProjectID, args)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	side := readSide()
	if side.Total != 1 || side.ChangesTotal != 0 || len(side.Counts) != 0 || string(side.Snapshot[0]) != `{"title": "公开调度事项"}` {
		t.Fatalf("side group revealed board details: %+v", side)
	}
	g.sql(`UPDATE feishu_chat_messages SET deleted=true,body='',search_text='' WHERE message_id='m'`)
	if side = readSide(); side.Total != 0 {
		t.Fatal("recalled source remained visible")
	}
}

func TestGroupBoardReadsEveryPage(t *testing.T) {
	g := newGate(t)
	g.PlanIntent = func(context.Context, routing.PlanRequest) (routing.Plan, error) {
		return routing.Plan{Mode: "read", Intent: "project", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "group"},
			EvidencePeriod: &routing.EvidencePeriod{Kind: "range", From: "2026-11-16", To: "2026-11-22", Evidence: "2026-11-16 至 2026-11-22"}}, nil
	}
	g.sql(`INSERT INTO feishu_bot_configs(tenant_key,app_id,credentials_generation,enabled) VALUES('tenant','app',1,true);
INSERT INTO feishu_chat_conversations(tenant_key,app_id,chat_id,kind) VALUES('tenant','app','group-north','group');
INSERT INTO project_chat_links(tenant_key,app_id,project_id,chat_id) VALUES('tenant','app','north','group-north');
INSERT INTO project_task_boards(tenant_key,app_id,project_id) VALUES('tenant','app','north');
SELECT set_config('omnirelay.task_actor','alice',true);
INSERT INTO project_tasks(tenant_key,app_id,project_id,id,title,status,position)
 SELECT 'tenant','app','north',step.n::text,'装配工序'||step.n,'done',step.n FROM generate_series(1,53) step(n) ORDER BY step.n;
UPDATE project_tasks SET created_at='2026-11-18 08:00+08',updated_at='2026-11-19 08:00+08';
INSERT INTO project_task_activity(tenant_key,app_id,project_id,task_id,kind,action,actor_id,actor_name,before_values,after_values,created_at)
 SELECT 'tenant','app','north',id,'change','task.moved','alice','小林','{"状态":"进行中"}','{"状态":"已完成"}','2026-11-19 08:00+08' FROM project_tasks;`)
	id := g.projectMention("large-board", "汇总 2026-11-16 至 2026-11-22 的正式工作")
	w, err := g.claim(g.ctx)
	if err != nil || w.Work != id {
		t.Fatal(w.Work, err)
	}
	c := ToolCall{Binding: w.Binding, Turn: 1}
	for _, bind := range []bool{true, false} {
		if _, err := g.useTurn(g.ctx, c, bind); err != nil {
			t.Fatal(err)
		}
	}
	read := func(args pmtools.Args) groupBoardResult {
		t.Helper()
		raw, err := g.projectTool(g.ctx, projectCall{ToolCall: c, Name: "task_board_get", Args: args})
		var out groupBoardResult
		if err != nil || json.Unmarshal(raw, &out) != nil {
			t.Fatalf("page %s failed: %s %v", args.String("page"), raw, err)
		}
		return out
	}
	first := read(pmtools.Args{})
	if got := read(pmtools.Args{"page": json.RawMessage("1")}); !reflect.DeepEqual(got, first) {
		t.Fatal("explicit and default first pages differ")
	}
	snapshots := map[string]bool{}
	events := map[string]bool{}
	for page, out := 1, first; ; page++ {
		if out.Page != page || out.Total != 53 || out.ChangesTotal != 106 || len(out.Snapshot) > 50 || len(out.Changes) > 50 {
			t.Fatalf("invalid page metadata: %+v", out)
		}
		for _, row := range out.Snapshot {
			var item struct {
				Code string `json:"task_code"`
			}
			if err := json.Unmarshal(row, &item); err != nil || item.Code == "" || snapshots[item.Code] {
				t.Fatalf("invalid/repeated snapshot %s", row)
			}
			snapshots[item.Code] = true
		}
		for _, row := range out.Changes {
			var change struct {
				Code   string `json:"task_code"`
				Action string `json:"action"`
			}
			if err := json.Unmarshal(row, &change); err != nil {
				t.Fatal(err)
			}
			key := change.Code + change.Action
			if change.Code == "" || change.Action == "" || events[key] {
				t.Fatalf("invalid/repeated event %s", row)
			}
			events[key] = true
		}
		if !out.HasMore {
			if page != 3 || len(out.Snapshot) != 0 || len(out.Changes) != 6 || out.NextPage != 0 {
				t.Fatalf("truncated or incomplete final page: %+v", out)
			}
			break
		}
		if out.NextPage != page+1 {
			t.Fatal("bad next page", out.NextPage)
		}
		out = read(pmtools.Args{"page": json.RawMessage(fmt.Sprint(out.NextPage))})
	}
	if len(snapshots) != 53 || len(events) != 106 {
		t.Fatalf("omitted facts: snapshots=%d events=%d", len(snapshots), len(events))
	}
	if _, err := g.projectTool(g.ctx, projectCall{ToolCall: c, Name: "task_board_get", Args: pmtools.Args{"page": json.RawMessage("0")}}); !errors.Is(err, pmtools.ErrArguments) {
		t.Fatal("invalid page accepted", err)
	}
	args := pmtools.Args{"chat_id": json.RawMessage(`"group-north"`)}
	if err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
		legacy, err := g.groupBoardProof(g.ctx, tx, w.Actor, w.Scope.ProjectID, args)
		if err != nil {
			return err
		}
		if legacy != "本群绑定项目的未完成任务共 0 项。" {
			t.Fatal("published open-task receipt shape changed", legacy)
		}
		fp, err := toolDigest(args)
		if err != nil {
			return err
		}
		digest, err := toolDigest(legacy)
		if err != nil {
			return err
		}
		_, err = tx.Exec(g.ctx, `INSERT INTO agent_project_tool_reads(work_id,tool,fingerprint,args,digest) VALUES($1,$2,$3,$4,$5)`, id, groupBoardRead, fp, args, digest)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check := func() error {
		return pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error { return g.checkToolReads(g.ctx, tx, id, w.Actor, w.Scope.ProjectID) })
	}
	if err := check(); err != nil {
		t.Fatal("old and paged receipts did not recheck", err)
	}
	g.sql(`UPDATE project_task_activity SET after_values=after_values||'{"完成结果":"验收结果已订正"}' WHERE task_id='53'`)
	if err := check(); !errors.Is(err, errToolReadStale) {
		t.Fatal("edited later-page evidence remained publishable", err)
	}
}
