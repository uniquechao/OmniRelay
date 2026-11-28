package group

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

// The journal stores only changed fields. For each field select the last
// recorded value through the cutoff, or the before-value of its next edit.
// The live row is evidence only when its last mutation predates the cutoff.
const groupBoardHistoryQuery = groupTaskBinding + `, events AS (
  SELECT e.id,e.task_id,e.created_at,e.action,e.before_values,e.after_values
  FROM project_task_activity e WHERE (e.tenant_key,e.app_id,e.project_id)=($1,$2,$3) AND e.kind='change'
), journal AS (
  SELECT task_id,min(created_at) AS first_activity,
    min(created_at) FILTER (WHERE action='task.created') AS created,
    (array_agg(after_values->>'状态' ORDER BY created_at,id) FILTER (WHERE action='task.created'))[1] AS initial_status,
    (array_agg(after_values->>'标题' ORDER BY created_at DESC,id DESC) FILTER (WHERE created_at<=$7 AND after_values ? '标题'))[1] AS past_title,
    (array_agg(before_values->>'标题' ORDER BY created_at,id) FILTER (WHERE created_at>$7 AND before_values ? '标题'))[1] AS next_title_before,
    (array_agg(after_values->>'状态' ORDER BY created_at DESC,id DESC) FILTER (WHERE created_at<=$7 AND after_values ? '状态'))[1] AS past_status,
    (array_agg(before_values->>'状态' ORDER BY created_at,id) FILTER (WHERE created_at>$7 AND before_values ? '状态'))[1] AS next_status_before,
    (array_agg(after_values->>'受阻原因' ORDER BY created_at DESC,id DESC) FILTER (WHERE created_at<=$7 AND after_values ? '受阻原因'))[1] AS past_block,
    (array_agg(before_values->>'受阻原因' ORDER BY created_at,id) FILTER (WHERE created_at>$7 AND before_values ? '受阻原因'))[1] AS next_block_before,
    (array_agg(after_values->>'完成结果' ORDER BY created_at DESC,id DESC) FILTER (WHERE created_at<=$7 AND after_values ? '完成结果'))[1] AS past_result,
    (array_agg(before_values->>'完成结果' ORDER BY created_at,id) FILTER (WHERE created_at>$7 AND before_values ? '完成结果'))[1] AS next_result_before,
    (array_agg(after_values->>'主负责人' ORDER BY created_at DESC,id DESC) FILTER (WHERE created_at<=$7 AND after_values ? '主负责人'))[1] AS past_owner
  FROM events GROUP BY task_id
), reconstructed AS (
  SELECT x.tenant_key,x.app_id,x.project_id,x.id,x.display_number,coalesce(x.created_at,j.created) AS created,
    CASE WHEN x.updated_at<=$7 THEN x.title ELSE coalesce(j.past_title,j.next_title_before) END AS title,
    CASE WHEN x.updated_at<=$7 THEN st.name ELSE coalesce(j.past_status,j.next_status_before) END AS status,
    CASE WHEN x.updated_at<=$7 THEN x.blocked_reason ELSE coalesce(j.past_block,j.next_block_before) END AS blocked_reason,
    CASE WHEN x.updated_at<=$7 THEN x.completion_note ELSE coalesce(j.past_result,j.next_result_before) END AS completion_result,
    coalesce(j.initial_status,CASE WHEN x.created_at=x.updated_at THEN st.name END) AS initial_status,
    CASE WHEN x.updated_at<=$7 OR j.past_owner=x.owner_member_id
      OR right(j.past_owner,length(x.owner_member_id)+2)='（'||x.owner_member_id||'）' THEN x.owner_member_id END AS owner_member_id
  FROM project_tasks x LEFT JOIN journal j ON j.task_id=x.id
  JOIN (VALUES ('todo','待开始'),('in_progress','进行中'),('blocked','受阻'),('done','已完成'),('cancelled','已取消')) st(id,name) ON st.id=x.status
  WHERE (x.tenant_key,x.app_id,x.project_id)=($1,$2,$3) AND x.deleted_at IS NULL
    AND coalesce(x.created_at,least(j.first_activity,x.updated_at))<=$7
), visible AS (
  SELECT t.id,t.display_number,t.title,t.created,t.initial_status,r.board,
    CASE WHEN r.board THEN project_task_code(p.short_code,t.display_number) END AS code,
    CASE WHEN r.board AND t.status IN ('待开始','进行中','受阻','已完成','已取消') THEN t.status END AS status,
    CASE WHEN r.board AND t.status='受阻' THEN nullif(left(t.blocked_reason,240),'') END AS blocked_reason,
    CASE WHEN r.board AND t.status='已完成' THEN nullif(left(t.completion_result,240),'') END AS completion_result,
    CASE WHEN r.board OR proof.owner_seen THEN nullif(o.name,'') END AS owner
  FROM binding r CROSS JOIN reconstructed t JOIN project_short_codes p USING(tenant_key,app_id,project_id) ` + groupTaskPublicJoins + `
  WHERE t.title IS NOT NULL AND (r.board OR proof.seen)
), changes AS (
  SELECT v.code,v.title,v.display_number,v.created AS stamp,0::bigint AS seq,'创建' AS action,NULL::text AS old_status,
    v.initial_status AS new_status,false AS reassigned,false AS renamed,NULL::text AS blocked_reason,NULL::text AS completion_result
  FROM visible v WHERE v.board AND v.created BETWEEN $8::timestamptz AND $7
  UNION ALL
  SELECT v.code,v.title,v.display_number,e.created_at,e.id,'变更',e.before_values->>'状态',e.after_values->>'状态',
    e.before_values->'主负责人' IS DISTINCT FROM e.after_values->'主负责人',
    e.before_values->'标题' IS DISTINCT FROM e.after_values->'标题',
    nullif(left(e.after_values->>'受阻原因',240),''),nullif(left(e.after_values->>'完成结果',240),'')
  FROM visible v JOIN events e ON e.task_id=v.id WHERE v.board AND e.created_at BETWEEN $8 AND $7
    AND e.action NOT IN ('task.created','task.deleted') AND (e.before_values->'状态' IS DISTINCT FROM e.after_values->'状态'
      OR e.before_values->'主负责人' IS DISTINCT FROM e.after_values->'主负责人' OR e.before_values->'标题' IS DISTINCT FROM e.after_values->'标题'
      OR nullif(e.after_values->>'受阻原因','') IS NOT NULL OR nullif(e.after_values->>'完成结果','') IS NOT NULL)
)
SELECT r.board,(SELECT count(*) FROM visible),
  coalesce((SELECT jsonb_object_agg(status,n) FROM (SELECT status,count(*) n FROM visible WHERE status IS NOT NULL GROUP BY status) counts),'{}'),
  coalesce((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('task_code',code,'title',title,'status',status,'owner',owner,
    'blocked_reason',blocked_reason,'completion_result',completion_result)) ORDER BY display_number)
    FROM (SELECT * FROM visible ORDER BY display_number LIMIT $9 OFFSET $10) page),'[]'),
  (SELECT count(*) FROM changes),
  coalesce((SELECT jsonb_agg(jsonb_strip_nulls(jsonb_build_object('task_code',code,'title_at_cutoff',title,'occurred_at',stamp,'action',action,
    'from_status',CASE WHEN old_status IN ('待开始','进行中','受阻','已完成','已取消') THEN old_status END,
    'to_status',CASE WHEN new_status IN ('待开始','进行中','受阻','已完成','已取消') THEN new_status END,
    'owner_changed',nullif(reassigned,false),'title_changed',nullif(renamed,false),'blocked_reason',blocked_reason,'completion_result',completion_result)) ORDER BY stamp,display_number,seq)
    FROM (SELECT * FROM changes ORDER BY stamp DESC,display_number,seq DESC LIMIT $9 OFFSET $10) page),'[]')
FROM binding r`

type groupBoardResult struct {
	ReceivedAt   time.Time         `json:"received_at"`
	Scope        string            `json:"scope"`
	AsOf         time.Time         `json:"as_of"`
	Timezone     string            `json:"business_timezone"`
	From         string            `json:"period_from,omitempty"`
	To           string            `json:"period_to,omitempty"`
	Total        int               `json:"snapshot_total"`
	Counts       map[string]int    `json:"status_counts"`
	Snapshot     []json.RawMessage `json:"snapshot"`
	ChangesTotal int               `json:"period_changes_total"`
	Changes      []json.RawMessage `json:"period_changes"`
	Coverage     string            `json:"coverage"`
	Page         int               `json:"page"`
	HasMore      bool              `json:"has_more"`
	NextPage     int               `json:"next_page,omitempty"`
}

func (s *Service) groupBoardHistory(ctx context.Context, tx pgx.Tx, actor identity.Principal, projectID string, args pmtools.Args) (groupBoardResult, error) {
	const pageSize = 50
	page := 1
	requested, paginated := args["page"]
	if paginated && (json.Unmarshal(requested, &page) != nil || page < 1 || page > 100000) {
		return groupBoardResult{}, pmtools.ErrArguments
	}
	out := groupBoardResult{Timezone: args.String("business_timezone"), From: args.String("date_from"), To: args.String("date_to")}
	loc, err := time.LoadLocation(out.Timezone)
	if err != nil || out.Timezone == "" || json.Unmarshal(args["received_at"], &out.AsOf) != nil || out.AsOf.IsZero() {
		return out, pmtools.ErrArguments
	}
	out.AsOf = out.AsOf.In(loc)
	out.ReceivedAt = out.AsOf
	var from *time.Time
	if out.From != "" || out.To != "" {
		first, err := time.ParseInLocation(time.DateOnly, out.From, loc)
		last, lastErr := time.ParseInLocation(time.DateOnly, out.To, loc)
		if err != nil || lastErr != nil || last.Before(first) {
			return out, pmtools.ErrArguments
		}
		from = &first
		last = last.AddDate(0, 0, 1).Add(-time.Microsecond)
		if last.Before(out.AsOf) {
			out.AsOf = last
		}
	}
	var main bool
	err = tx.QueryRow(ctx, groupBoardHistoryQuery, actor.TenantKey, actor.AppID, projectID, args.String("chat_id"), actor.AccountID, args.String("message_id"), out.AsOf, from, pageSize, (page-1)*pageSize).
		Scan(&main, &out.Total, &out.Counts, &out.Snapshot, &out.ChangesTotal, &out.Changes)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, access.ErrForbidden
	}
	if err != nil {
		return out, err
	}
	out.Scope = "项目协作群正式任务看板"
	out.Coverage = "快照按截至时刻重建；缺少日期或标题依据、已删除的任务不列入，状态或负责人缺少依据时省略。受阻原因、完成结果摘录对应正式字段的前 240 字。期间变更仅含已记录的创建、状态、阻因、结果、标题或负责人变化；未指定期间时不统计变更。"
	if !main {
		out.Scope = "本群公开消息已佐证的正式任务"
		out.Coverage = "仅列截至时已有公开消息佐证的标题和可核实的群内负责人；本群没有查看项目看板状态与变更记录的授权。"
	}
	out.Page, out.HasMore = page, page*pageSize < max(out.Total, out.ChangesTotal)
	if out.HasMore {
		out.NextPage = page + 1
	}
	out.Coverage += "每页最多列 50 项快照及 50 项变更。快照按任务编号分页；变更由近及远分页，页内按发生时间列出。"
	return out, nil
}
