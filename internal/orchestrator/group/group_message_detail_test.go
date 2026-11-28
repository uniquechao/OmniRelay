package group

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/chat"
	"github.com/uniquechao/OmniRelay/internal/project"
	"github.com/uniquechao/OmniRelay/internal/routing"
)

func TestGroupLongMessagePagesAndRecall(t *testing.T) {
	g := newGate(t)
	g.Projects = project.New(g.DB, g.Roles, nil, nil, chat.New(g.DB, g.Tenant, g.App, 1, acceptanceChatSource{}, nil, g.Roles.Check, chat.ReceiptSources{}), false)
	g.PlanIntent = func(context.Context, routing.PlanRequest) (routing.Plan, error) {
		return routing.Plan{Intent: "project", Mode: "read", GroupReply: &routing.GroupResponse{Kind: "answer", Scope: "group"}}, nil
	}
	g.sql(`INSERT INTO feishu_bot_configs(tenant_key,app_id,credentials_generation,enabled) VALUES('tenant','app',1,true);
		INSERT INTO feishu_chat_conversations(tenant_key,app_id,chat_id,kind) VALUES('tenant','app','group-north','group');
		INSERT INTO project_chat_links(tenant_key,app_id,project_id,chat_id) VALUES('tenant','app','north','group-north');
		INSERT INTO feishu_chat_messages(tenant_key,app_id,chat_id,message_id,sent_at,updated_at,search_text,thread_id,sender_id)
		VALUES('tenant','app','group-north','minutes',now()-interval '1 minute',now(),repeat('甲🦋',2048)||repeat('乙',4096)||'最终决议：周三验收。','','ou_private'),
			('tenant','app','group-north','long-post',now()-interval '1 minute',now(),repeat('丙',131073),'','ou_private'),
			('tenant','app','group-south','foreign',now()-interval '1 minute',now(),'其他群决议','','ou_private'),
			('tenant','app','group-north','private',now()-interval '1 minute',now(),'话题内消息','thread','ou_private'),
			('tenant','app','group-north','future',now()+interval '1 day',now(),'未来消息','','ou_private');`)
	id := g.projectMention("detail", "核对本群纪要的结论")
	completedPersonalTurn(t, g, func(c ToolCall) string {
		read := func(message string, page int) string {
			t.Helper()
			args := pmtools.Args{}
			if message != "" {
				args["message_id"], _ = json.Marshal(message)
				args["page"], _ = json.Marshal(page)
			}
			body, err := g.projectTool(g.ctx, projectCall{ToolCall: c, Name: "chat_search_messages", Args: args})
			if err != nil {
				t.Fatal(err)
			}
			return string(body)
		}
		if list := read("", 0); !strings.Contains(list, `"truncated":true`) || !strings.Contains(list, strings.Repeat("甲🦋", 250)) || strings.Contains(list, strings.Repeat("甲🦋", 251)) || strings.Contains(list, "最终决议") {
			t.Fatal("list did not retain its 500-character excerpt")
		}
		for i, want := range []string{strings.Repeat("甲🦋", 2048), strings.Repeat("乙", 4096), "最终决议：周三验收。"} {
			body := read("minutes", i+1)
			var result struct {
				Items []struct{ ID, Text string }
				More  bool `json:"has_more"`
				Next  int  `json:"next_page"`
			}
			if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Items) != 1 || result.Items[0].ID != "minutes" || result.Items[0].Text != want ||
				result.More != (i < 2) || i < 2 && result.Next != i+2 || i == 2 && result.Next != 0 || strings.Contains(body, "ou_private") {
				t.Fatalf("wrong page %d navigation or contents: %v", i+1, err)
			}
		}
		for _, blocked := range []string{"foreign", "private", "future"} {
			if body := read(blocked, 1); !strings.Contains(body, `"items":[]`) {
				t.Fatalf("inaccessible message %s disclosed: %s", blocked, body)
			}
		}
		args := pmtools.Args{"chat_id": json.RawMessage(`"group-south"`), "message_id": json.RawMessage(`"foreign"`)}
		if _, err := g.projectTool(g.ctx, projectCall{ToolCall: c, Name: "chat_search_messages", Args: args}); !errors.Is(err, access.ErrForbidden) {
			t.Fatal("allowed different chat", err)
		}
		if body := read("long-post", 32); !strings.Contains(body, `"read_limit_chars":131072`) || !strings.Contains(body, `"has_more":false`) || !strings.Contains(body, `"truncated":true`) || strings.Contains(body, `"next_page"`) {
			t.Fatal("failed to expose the bounded read limit")
		}
		return "纪要最终决议为周三验收。"
	})
	g.state(id, "ready")
	g.sql(`UPDATE feishu_chat_messages SET deleted=true,body='',search_text='' WHERE message_id='minutes'`)
	g.step()
	g.state(id, "suppressed")
	if len(g.replies) != 0 {
		t.Fatal("sent an answer after the source was recalled")
	}
}
