package group

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/agent/dsh"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/chat"
	"github.com/uniquechao/OmniRelay/internal/project"
	"github.com/uniquechao/OmniRelay/internal/routing"
)

// Reproduce the original failure at the durable work boundary: after a
// successful private read, claiming the same draft must produce the same DSH input.
func TestGroupDraftRetryKeepsNativeInput(t *testing.T) {
	g := newGate(t)
	const question = "请根据成员日报起草项目简报"
	g.PlanIntent = func(context.Context, routing.PlanRequest) (routing.Plan, error) {
		return routing.Plan{Intent: "project", Mode: "draft", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "personal"}, Actions: []routing.PlannedAction{{Tool: "briefing_save", Evidence: question, Fields: map[string]string{"business_date": "@today"}, Generate: []string{"title", "body"}}}}, nil
	}
	id := g.projectMention("weekly-retry", question)
	var first dsh.Binding
	g.Execute = func(ctx context.Context, b dsh.Binding) (dsh.Result, error) {
		first = b
		call := ToolCall{Binding: b, Turn: 1}
		if _, err := g.useTurn(ctx, call, true); err != nil {
			t.Fatal(err)
		}
		if _, err := g.useTurn(ctx, call, false); err != nil {
			t.Fatal(err)
		}
		if _, err := g.projectTool(ctx, projectCall{ToolCall: call, Name: "project_get", Args: pmtools.Args{}}); err != nil {
			t.Fatal(err)
		}
		return dsh.Result{}, errors.New("transient interruption after read")
	}
	if err := g.Step(g.ctx); err == nil {
		t.Fatal("expected transient execution error")
	}
	var private bool
	if err := g.DB.QueryRow(g.ctx, "SELECT (semantic_plan #>> '{group_reply,private_sources}')::bool FROM agent_group_work WHERE id=$1", id).Scan(&private); err != nil || !private {
		t.Fatal("private receipt was not retained", err)
	}
	g.sql("UPDATE agent_group_work SET available_at=now() WHERE id=$1", id)
	completedPersonalTurn(t, g, func(c ToolCall) string {
		if c.Prompt != first.Prompt || c.Session != first.Session || c.Generation <= first.Generation {
			t.Fatal("runtime retry changed its native input")
		}
		return "# 项目简报\n\n受限资料详情"
	})
	g.step()
	g.state(id, "sent")
	if len(g.texts) != 1 || !strings.Contains(g.texts[0], "工作台") || strings.Contains(g.texts[0], "受限资料详情") {
		t.Fatal("private material sent to group")
	}
}

func TestGroupImmutableConflictDeliversOneFailureReceipt(t *testing.T) {
	g := newGate(t)
	id := g.projectMention("immutable-clash", "请说明本群进度")
	g.Execute = func(context.Context, dsh.Binding) (dsh.Result, error) {
		return dsh.Result{}, dsh.ErrWorkBindingConflict
	}
	g.step()
	g.state(id, "ready")
	g.step()
	g.state(id, "sent")
	var reason string
	if err := g.DB.QueryRow(g.ctx, "SELECT reason FROM agent_group_work WHERE id=$1", id).Scan(&reason); err != nil || reason != workBindingConflict || len(g.texts) != 1 || !strings.Contains(g.texts[0], "未能生成答复") {
		t.Fatal("missing terminal group receipt", reason, err)
	}
	if err := g.Step(g.ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal("permanent failure redelivered", err)
	}
}

func TestLiveGroupWeeklyBriefDelivery(t *testing.T) {
	runLiveWeeklyBrief(t, "现场反馈")
}

func TestLiveGroupWeeklyBriefNoProgress(t *testing.T) {
	runLiveWeeklyBrief(t, "仅问询")
}

func TestLiveGroupWeeklyBriefBoardOnly(t *testing.T) {
	runLiveWeeklyBrief(t, "仅看板")
}

func runLiveWeeklyBrief(t *testing.T, scenario string) {
	t.Helper()
	if os.Getenv("OMNI_REAL_MODEL_ACCEPTANCE") != "1" {
		t.Skip("requires isolated live-model environment")
	}
	g, _, _, _ := openImageGate(t)
	g.Channels["feishu"] = g.Channels["internal"]
	chats := chat.New(g.DB, g.Tenant, g.App, 1, acceptanceChatSource{}, nil, g.Roles.Check, chat.ReceiptSources{})
	g.ReadThread = chats.AgentThread
	g.Projects = project.New(g.DB, g.Roles, nil, nil, chats, false)
	g.sql(`INSERT INTO feishu_bot_configs(tenant_key,app_id,credentials_generation,enabled) VALUES('tenant','app',1,true);
INSERT INTO feishu_chat_conversations(tenant_key,app_id,chat_id,kind) VALUES('tenant','app','group-north','group');
INSERT INTO project_chat_links(tenant_key,app_id,project_id,chat_id) VALUES('tenant','app','north','group-north');
INSERT INTO feishu_chat_sync(tenant_key,app_id,chat_id,full_at,covered_until,state) VALUES('tenant','app','group-north',now(),now()+interval '20 minutes','complete')
ON CONFLICT (tenant_key,app_id,chat_id,thread_id) DO UPDATE SET full_at=now(),covered_until=excluded.covered_until,state='complete';
INSERT INTO project_task_boards(tenant_key,app_id,project_id) VALUES('tenant','app','north');
INSERT INTO project_sources(tenant_key,app_id,project_id,kind,id,title,body)
VALUES('tenant','app','north','document','secret','私有资料','PRIVATE-BRIEF-ONLY');
INSERT INTO project_source_readers VALUES('tenant','app','north','document','secret','alice')`)
	receive := func(message, text string) string {
		t.Helper()
		var id string
		err := pgx.BeginFunc(g.ctx, g.DB, func(tx pgx.Tx) error {
			var err error
			id, err = Accept(g.ctx, tx, g.Channels["feishu"], Envelope{Tenant: g.Tenant, App: g.App, Mode: GroupReply, Channel: "feishu", Account: "alice", Chat: "group-north", Message: message, Text: text, Received: time.Now(), Mention: true})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for _, noise := range []struct{ key, question, answer string }{
		{"noise-one", "查一下绯红传感器是不是已经量产？", "我已收到关于绯红传感器的查询。"},
		{"noise-two", "灰鹭支线已经验收了吗？", "我还没有查到灰鹭支线的验收结论。"},
	} {
		prev := receive(noise.key, noise.question)
		g.sql("UPDATE agent_group_work SET state='sent',platform_message_id=$2,response_text=$3,needs_plan=false WHERE id=$1", prev, noise.key+"-reply", noise.answer)
		g.sql(`INSERT INTO feishu_chat_messages(tenant_key,app_id,chat_id,message_id,sender_kind,sender_id,body,search_text,sent_at,updated_at,visible_in_chat)
    VALUES('tenant','app','group-north',$1,'user','login-a',$2,$2,now(),now(),true),
    ('tenant','app','group-north',$3,'app','bot-weekly',$4,$4,now(),now(),true)`, noise.key, noise.question, noise.key+"-reply", noise.answer)
	}
	if scenario == "现场反馈" {
		g.sql(`INSERT INTO feishu_chat_messages(tenant_key,app_id,chat_id,message_id,sender_kind,sender_id,sender_name,body,search_text,sent_at,updated_at,visible_in_chat)
VALUES('tenant','app','group-north','msg-business','user','login-a','小林','二号线现场复检记录。'||repeat('序列读数稳定。',85)||'扭矩复检通过，工装记录已签字。',
 '二号线现场复检记录。'||repeat('序列读数稳定。',85)||'扭矩复检通过，工装记录已签字。',now(),now(),true);
SELECT set_config('omnirelay.task_actor','alice',true);
INSERT INTO project_tasks(tenant_key,app_id,project_id,id,title,status,position,blocked_reason,completion_note)
VALUES('tenant','app','north','optical','光栅校准','done',1,'','四路采样误差均通过验收'),
 ('tenant','app','north','acoustic','声学回采','blocked',2,'隔离板尚未到货','');
INSERT INTO project_task_activity(tenant_key,app_id,project_id,task_id,kind,action,actor_id,actor_name,before_values,after_values)
VALUES('tenant','app','north','optical','change','task.moved','alice','小林','{"状态":"进行中"}','{"状态":"已完成","完成结果":"四路采样误差均通过验收"}'),
      ('tenant','app','north','acoustic','change','task.moved','alice','小林','{"状态":"进行中"}','{"状态":"受阻","受阻原因":"隔离板尚未到货"}')`)
	}
	if scenario == "仅看板" {
		g.sql(`SELECT set_config('omnirelay.task_actor','alice',true);
INSERT INTO project_tasks(tenant_key,app_id,project_id,id,title,status,position,blocked_reason) VALUES
 ('tenant','app','north','release','现场版本上线','done',1,''),('tenant','app','north','pilot','分拣设备试点','blocked',2,'xx嗯');
INSERT INTO project_task_activity(tenant_key,app_id,project_id,task_id,kind,action,actor_id,actor_name,before_values,after_values)
VALUES ('tenant','app','north','release','change','task.moved','alice','小林','{"状态":"进行中"}','{"状态":"已完成"}'),
       ('tenant','app','north','pilot','change','task.moved','alice','小林','{"状态":"进行中"}','{"状态":"受阻","受阻原因":"xx嗯"}')`)
	}
	id := receive("om_summary", "总结下项目周截面简报")
	g.step()
	g.state(id, "ready")
	g.step()
	g.state(id, "sent")
	if len(g.replies) != 1 || g.replies[0].Message != "om_summary" || len(g.texts) != 1 {
		t.Fatalf("unexpected group receipt: %q", g.texts)
	}
	body := g.texts[0]
	t.Logf("隔离飞书群收到的简报正文\n%s", body)
	var plan routing.Plan
	var sourceReads, detailReads, boardReads, writes, briefs int
	if err := g.DB.QueryRow(g.ctx, `SELECT semantic_plan,
        (SELECT count(*) FROM agent_project_tool_reads WHERE work_id=w.id AND tool=$2),
        (SELECT count(*) FROM agent_project_tool_reads WHERE work_id=w.id AND tool=$2 AND args->>'message_id'='msg-business'),
        (SELECT count(*) FROM agent_project_tool_reads WHERE work_id=w.id AND tool=$3),
        (SELECT count(*) FROM agent_project_tool_calls WHERE work_id=w.id),(SELECT count(*) FROM project_daily_briefs)
        FROM agent_group_work w WHERE id=$1`, id, project.GroupMessageRead, groupBoardRead).Scan(&plan, &sourceReads, &detailReads, &boardReads, &writes, &briefs); err != nil {
		t.Fatal(err)
	}
	if plan.GroupReply == nil || plan.GroupReply.Scope != "group" || plan.GroupReply.PrivateSources || plan.Mode != "draft" || plan.EvidencePeriod == nil || plan.EvidencePeriod.Kind != "this_week" || sourceReads == 0 || boardReads == 0 || writes != 0 || briefs != 0 {
		p, _ := json.Marshal(plan)
		t.Fatalf("unexpected outcome %s / chat=%d board=%d writes=%d saved=%d", p, sourceReads, boardReads, writes, briefs)
	}
	if scenario == "现场反馈" && detailReads == 0 {
		t.Fatal("missing original long message read")
	}
	for _, hidden := range []string{"绯红", "灰鹭", "xx嗯", "msg-business", "noise-one", "noise-two", "om_summary", "group-north", "chat_search_messages", "task_board_get", "PRIVATE-BRIEF-ONLY", "工作台"} {
		if strings.Contains(body, hidden) {
			t.Fatalf("disclosed %s: %s", hidden, body)
		}
	}
	for _, fact := range [][]string{{"光栅", "四路采样"}, {"隔离板", "隔离电路板"}, {"扭矩", "扭力", "工装记录"}} {
		present := false
		for _, word := range fact {
			present = present || strings.Contains(body, word)
		}
		if present != (scenario == "现场反馈") {
			t.Fatalf("incorrect business fact %v (%s): %s", fact, scenario, body)
		}
	}
	if scenario == "仅看板" {
		for _, fact := range []string{"现场版本", "分拣", "受阻"} {
			if !strings.Contains(body, fact) {
				t.Fatalf("missing board fact %s in %s", fact, body)
			}
		}
		if strings.Contains(body, "已成功上线") || strings.Contains(body, "已顺利上线") || strings.Contains(body, "已成功部署") {
			t.Fatalf("described board closure as a production outcome: %s", body)
		}
	}
	if scenario == "仅问询" {
		clear := false
		for _, phrase := range []string{"无", "未见", "未发现", "没有", "未记录", "未找到", "未提取", "未核实", "未查到", "尚未", "未有"} {
			clear = clear || strings.Contains(body, phrase)
		}
		if !clear || len([]rune(body)) > 160 {
			t.Fatalf("expected a concise evidence-based empty report: %s", body)
		}
	}
}
