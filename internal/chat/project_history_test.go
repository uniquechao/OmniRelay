package chat

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/identity"
	"github.com/uniquechao/OmniRelay/internal/orchestrator"
)

func TestProjectHistoryCoverageAndGroupOrigins(t *testing.T) {
	source := &fakeSource{members: map[string][]Member{"oc_week": {{OpenID: "ou_alice"}}}}
	s, ctx := testChat(t, source)
	actor := identity.Principal{TenantKey: s.tenant, AppID: s.app, AccountID: "alice", OpenID: "ou_alice"}
	sql := func(q string) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sql(`INSERT INTO feishu_chat_conversations(tenant_key,app_id,chat_id,kind)
		VALUES('tenant_chat','cli_chat','oc_week','group');
		INSERT INTO project_chat_links(tenant_key,app_id,chat_id,project_id)
		VALUES('tenant_chat','cli_chat','oc_week','north');
		INSERT INTO agent_group_work(tenant_key,app_id,channel,account_id,chat_id,thread_id,message_id,config_version,project_id,
			membership_generation,assignment_version,permission_version,deadline,mode,state,platform_message_id)
		VALUES ('tenant_chat','cli_chat','feishu','alice','oc_week','','om_q',1,'north','m',1,1,now(),'group_reply','sent','om_a');
		INSERT INTO feishu_chat_messages(tenant_key,app_id,chat_id,message_id,sent_at,updated_at,deleted)
		VALUES('tenant_chat','cli_chat','oc_week','om_recall','2026-03-05','2026-03-05',true)`)
	zone, _ := time.LoadLocation("America/New_York")
	cut := time.Date(2026, 3, 8, 13, 55, 30, 450_000_000, zone)
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, zone)
	day := from.AddDate(0, 0, 1)
	filter := ProjectMessageSearch{DateFrom: "2026-03-02", DateTo: "2026-03-08", Location: zone, Page: 1, GroupCutoff: &cut}
	message := func(id, text, kind string, at time.Time) orchestrator.ChatMessage {
		raw, _ := json.Marshal(map[string]string{"text": text})
		return orchestrator.ChatMessage{ChatID: "oc_week", ID: id, SenderKind: kind, SenderID: kind, Type: "text", SentAt: at, Body: string(raw)}
	}
	source.history = func(q HistoryQuery) (Page[orchestrator.ChatMessage], error) {
		if q.Start == nil || q.End == nil || !q.Start.Equal(from) || !q.End.Equal(cut.Truncate(time.Second).Add(time.Second)) || q.ChatID != "oc_week" || q.ThreadID != "" {
			t.Fatalf("upstream range %v", q)
		}
		if q.Cursor == "" {
			return Page[orchestrator.ChatMessage]{Next: "page-two", Items: []orchestrator.ChatMessage{
				message("om_discussion", "客户验收已签字", "user", day),
				message("om_recall", "撤回内容", "user", day),
				message("om_q", "写一份周报", "user", day),
				message("om_outside", "期间前", "user", from.Add(-time.Second)),
			}}, nil
		}
		if q.Cursor != "page-two" {
			t.Fatal(q.Cursor)
		}
		return Page[orchestrator.ChatMessage]{Items: []orchestrator.ChatMessage{
			message("om_discussion", "客户验收已签字", "user", day),
			message("om_a", "已收到", "app", day),
			message("om_ci", "生产构建成功", "app", day),
			message("om_late", "提问后", "user", cut.Add(time.Millisecond)),
		}}, nil
	}
	type hit struct{ ID, Text, Provenance string }
	type packet struct {
		Items    []hit
		Coverage historyCoverage `json:"history_coverage"`
	}
	search := func(f ProjectMessageSearch, who identity.Principal) (packet, error) {
		t.Helper()
		var out packet
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			v, err := s.SearchProjectMessages(ctx, tx, who, "north", "oc_week", f)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return err
			}
			return json.Unmarshal(raw, &out)
		})
		return out, err
	}
	page, err := search(filter, actor)
	if err != nil || page.Coverage.State != "verified" || page.Coverage.Source != "feishu_history" || len(source.queries) != 2 || len(page.Items) != 4 {
		t.Fatal(page, source.queries, err)
	}
	origins := map[string]string{}
	for _, item := range page.Items {
		origins[item.ID] = item.Provenance
	}
	if origins["om_q"] != "project_agent_request" || origins["om_a"] != "project_agent_reply" {
		t.Fatal(origins)
	}
	for _, id := range []string{"om_discussion", "om_ci"} {
		if v, ok := origins[id]; !ok || v != "" {
			t.Fatal("ordinary business source misclassified", id, origins)
		}
	}
	detail := filter
	detail.MessageID = "om_a"
	exact, err := search(detail, actor)
	if err != nil || len(exact.Items) != 1 || exact.Items[0].Provenance != "project_agent_reply" || len(source.queries) != 2 {
		t.Fatal("message detail lost provenance or repeated the history scan", exact, err)
	}
	recheck := filter
	recheck.Recheck = true
	old, err := search(recheck, actor)
	if err != nil || old.Coverage.State != "" || len(source.queries) != 2 {
		t.Fatalf("replay fetched history or changed old response shape: %v %v", old, err)
	}
	receipt := func(origins bool) string {
		t.Helper()
		var result []byte
		r := recheck
		r.RecheckOrigins = origins
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			v, err := s.SearchProjectMessages(ctx, tx, actor, "north", "oc_week", r)
			if err != nil {
				return err
			}
			result, err = json.Marshal(v.(ProjectMessagePage).Receipt())
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(result)
	}
	withOrigins, older := receipt(true), receipt(false)
	if !strings.Contains(withOrigins, "project_agent_reply") || strings.Contains(older, "project_agent_reply") {
		t.Fatal("lost archived proof format or origin")
	}
	sql(`UPDATE agent_group_work SET state='unknown' WHERE message_id='om_q'`)
	if receipt(true) == withOrigins || receipt(false) != older {
		t.Fatal("changed origin did not invalidate exactly its own proof format")
	}
	sql(`UPDATE feishu_chat_sync SET state='complete',full_at=now(),covered_until='2026-03-09T00:00:00Z' WHERE chat_id='oc_week'`)
	page, err = search(filter, actor)
	if err != nil || page.Coverage.State != "verified" || page.Coverage.Source != "local_archive" || len(source.queries) != 2 {
		t.Fatal(page, err)
	}
	scope := filter
	scope.DateFrom, scope.DateTo, scope.Query = "", "", "验收"
	page, err = search(scope, actor)
	if err != nil || page.Coverage.State != "index_only" || len(page.Items) != 1 || !strings.Contains(page.Items[0].Text, "验收") {
		t.Fatal(page, err)
	}
	sql(`UPDATE feishu_chat_sync SET full_at=NULL,covered_until=NULL WHERE chat_id='oc_week'`)
	source.history = func(HistoryQuery) (Page[orchestrator.ChatMessage], error) {
		return Page[orchestrator.ChatMessage]{}, ErrUnavailable
	}
	page, err = search(filter, actor)
	if err != nil || page.Coverage.State != "incomplete" || len(page.Items) != 4 {
		t.Fatal(page, err)
	}
	source.history = func(HistoryQuery) (Page[orchestrator.ChatMessage], error) {
		return Page[orchestrator.ChatMessage]{}, ErrAccessLost
	}
	if _, err = search(filter, actor); !errors.Is(err, ErrAccessLost) {
		t.Fatal("served local rows after source revocation", err)
	}
	source.history = func(HistoryQuery) (Page[orchestrator.ChatMessage], error) {
		source.members["oc_week"] = nil
		return Page[orchestrator.ChatMessage]{}, nil
	}
	if _, err = search(filter, actor); !errors.Is(err, ErrAccessLost) {
		t.Fatal("exposed fetched data after membership changed mid-scan", err)
	}
	q := len(source.queries)
	actor.AccountID, actor.OpenID = "bob", "ou_bob"
	if _, err = search(filter, actor); !errors.Is(err, ErrAccessLost) || len(source.queries) != q {
		t.Fatal("non-member read history", err)
	}
}
