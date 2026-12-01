package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/chat"
	"github.com/uniquechao/OmniRelay/internal/drive"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

func ToolStatus(err error) int {
	switch {
	case err == nil:
		return 200
	case errors.Is(err, errDenied), errors.Is(err, chat.ErrAccessLost), errors.Is(err, pgx.ErrNoRows):
		return 403
	case errors.Is(err, errInput), errors.Is(err, pmtools.ErrArguments):
		return 400
	case errors.Is(err, errBoardVersion), errors.Is(err, errConflict), errors.Is(err, errTaskVersion), errors.Is(err, errRequestKey), errors.Is(err, errMoveKey):
		return 409
	default:
		return 503
	}
}

// RunTool is called inside the Gateway's authorized work transaction. No actor or project
// selector is accepted in the model arguments.
// GroupMessageRead is a Gateway-owned receipt type. The intake cutoff is bound
// by the Gateway and is not part of the model-facing tool schema.
const GroupMessageRead = "group_chat_messages"

func (s *Service) RunTool(ctx context.Context, tx pgx.Tx, actor identity.Principal, projectID, name string, a pmtools.Args) (any, error) {
	return s.runTool(ctx, tx, actor, projectID, name, a, false)
}

func (s *Service) runTool(ctx context.Context, tx pgx.Tx, actor identity.Principal, projectID, name string, a pmtools.Args, recheck bool) (any, error) {
	catalogName, input := name, a
	if name == GroupMessageRead {
		catalogName = "chat_search_messages"
		input = maps.Clone(a)
		delete(input, "received_at")
	}
	if recheck && catalogName == "chat_search_messages" && a.String("read_proof") != "" {
		input = maps.Clone(input)
		delete(input, "read_proof")
	}
	t, ok := pmtools.Lookup(catalogName)
	if !ok {
		return nil, errInput
	}
	// Project PM work is bound to a formal member and their membership generation.
	grant, err := s.roles.ProjectGrant(ctx, tx, actor, projectID)
	if err != nil {
		return nil, err
	}
	if !grant.Member {
		return nil, errDenied
	}
	allowed, err := s.roles.CheckInOrganizationMutation(ctx, tx, actor, t.Action, projectID)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errDenied
	}
	if err = t.Validate(input); err != nil {
		return nil, err
	}
	if catalogName == "chat_search_messages" {
		from, to := a.String("date_from"), a.String("date_to")
		term := strings.TrimSpace(a.String("q"))
		messageID := a.String("message_id")
		if _, exact := a["message_id"]; exact && (strings.TrimSpace(messageID) == "" || len(messageID) > 160 || a.Int("page") > chat.MaxProjectMessagePages) {
			return nil, errInput
		}
		if !validReportRange(from, to) || len([]rune(term)) > 200 || (name != GroupMessageRead && messageID == "" && term == "" && (from == "" || to == "")) {
			return nil, errInput
		}
		reader, ok := s.chat.(interface {
			SearchProjectMessages(context.Context, pgx.Tx, identity.Principal, string, string, chat.ProjectMessageSearch) (any, error)
		})
		if !ok {
			return nil, errUnavailable
		}
		loc, err := scope(actor, projectID).toolReadLocation(ctx, tx, a)
		if err != nil {
			return nil, err
		}
		filter := chat.ProjectMessageSearch{Query: term, MessageID: messageID, DateFrom: from, DateTo: to, Location: loc, Page: max(int64(1), a.Int("page")), Recheck: recheck, RecheckOrigins: recheck && a.String("read_proof") == "message_origins"}
		if name == GroupMessageRead {
			var cutoff time.Time
			if json.Unmarshal(a["received_at"], &cutoff) != nil || cutoff.IsZero() {
				return nil, errInput
			}
			filter.GroupCutoff = &cutoff
		}
		return reader.SearchProjectMessages(ctx, tx, actor, projectID, a.String("chat_id"), filter)
	}
	bound := *s
	bound.mutation = tx
	return bound.executeTool(ctx, scope(actor, projectID), actor, name, a)
}

// Replaying a committed write may return only its original receipt and still requires
// the actor to have authority over the particular resource.
func (s *Service) AuthorizeToolReceipt(ctx context.Context, tx pgx.Tx, actor identity.Principal, projectID, name string, a pmtools.Args) error {
	switch name {
	case "meeting_mark":
		return s.checkMeetingFile(ctx, tx, scope(actor, projectID), actor, a.String("file_ref"))
	case "task_update", "task_transition", "task_move", "task_feedback_submit":
		k := scope(actor, projectID)
		task, err := k.task(ctx, tx, a.String("task_id"), time.Now())
		if err != nil {
			return err
		}
		g, err := s.roles.ProjectGrant(ctx, tx, actor, projectID)
		if err != nil {
			return err
		}
		if name == "task_feedback_submit" {
			if !g.CanComment || !ownTask(task, g.MemberID) {
				return errDenied
			}
		} else if !g.CanAssign && (!g.CanUpdateOwn || !ownTask(task, g.MemberID)) {
			return errDenied
		}
	case "task_evidence_link":
		_, err := s.source(ctx, tx, scope(actor, projectID), actor, a.String("source_kind"), a.String("source_id"))
		return err
	case "task_candidate_review":
		k := scope(actor, projectID)
		var refs []candidateRef
		if err := tx.QueryRow(ctx, "SELECT sources FROM project_task_candidates WHERE "+projectWhere+" AND id=$4 AND submitted_by=$5", k.args(a.String("candidate_id"), actor.AccountID)...).Scan(&refs); err != nil {
			return err
		}
		_, err := s.candidateEvidence(ctx, tx, k, actor, refs)
		return err
	case "member_add", "member_set_role", "member_update", "member_remove":
		var manager bool
		err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM project_members WHERE "+projectWhere+" AND account_id=$4 AND role='manager')", scope(actor, projectID).args(a.String("account_id"))...).Scan(&manager)
		if err != nil {
			return err
		}
		requested := a.String("project_role")
		if access.IsProjectRole(a.String("role")) {
			requested = a.String("role")
		}
		previous := a.String("expected_project_role")
		roleChange := requested != "" && requested != previous && (requested == access.RoleProjectAdmin || previous == access.RoleProjectAdmin)
		if manager || a.String("role") == "manager" || roleChange {
			ok, err := s.roles.CheckInOrganizationMutation(ctx, tx, actor, "project.delegate", projectID)
			if err != nil {
				return err
			}
			if !ok {
				return errDenied
			}
		}
	case "chat_bind", "chat_unbind", "chat_set_primary":
		id := a.String("chat_id")
		if _, err := s.chat.ProjectGroupForMutation(ctx, tx, actor, id); err != nil {
			return err
		}
		link, err := assignment(ctx, tx, actor, id)
		if err != nil {
			return err
		}
		if link.ProjectID != "" && link.ProjectID != projectID {
			return errDenied
		}
	}
	return nil
}

func (s *Service) executeTool(ctx context.Context, k taskScope, actor identity.Principal, name string, a pmtools.Args) (any, error) {
	tx := s.mutation
	version := a.Int("expected_version")
	q := url.Values{}
	for _, key := range []string{"q", "role", "date_from", "date_to", "status", "owner_member_id"} {
		if _, ok := a[key]; ok {
			q.Set(key, a.String(key))
		}
	}
	page := max(int64(1), a.Int("page"))
	q.Set("page", strconv.FormatInt(page, 10))
	q.Set("page_size", "25")
	switch name {
	case "project_get", "project_update":
		p, err := k.profile(ctx, tx)
		if err != nil || name == "project_get" {
			return p, err
		}
		if len(a) < 2 {
			return nil, errInput
		}
		in := profileInput{Name: p.Name, Status: p.Status, Background: p.Background}
		raw, _ := json.Marshal(a)
		if err = json.Unmarshal(raw, &in); err != nil {
			return nil, errInput
		}
		if in.Status == "archived" {
			return nil, errInput
		}
		return s.updateProfile(ctx, k, actor, version, &in, nil)
	case "member_candidates":
		return s.findMemberCandidates(ctx, k, actor, a.String("q"), int(page))
	case "member_list":
		if purpose := a.String("purpose"); purpose != "" {
			if purpose != "assignment" || a.String("role") != "" {
				return nil, errInput
			}
			rows, err := tx.Query(ctx, groupPeople+`, choices AS (
              SELECT m.member_id AS id,coalesce(nullif(a.name,''),m.member_id) AS name FROM project_members m JOIN accounts a ON
              (a.tenant_key,a.app_id,a.id)=(m.tenant_key,m.app_id,m.account_id) WHERE (m.tenant_key,m.app_id,m.project_id)=($1,$2,$3) AND a.active AND m.role!='revoked'
              UNION ALL SELECT id,display_name FROM people WHERE role IS NULL)
              SELECT jsonb_build_object('member_id',id,'name',name) FROM choices WHERE strpos(lower(name||' '||id),lower($4))>0 ORDER BY name,id LIMIT 25 OFFSET $5`, k.args(a.String("q"), (page-1)*25)...)
			if err != nil {
				return nil, err
			}
			return collectToolItems(rows)
		}
		rows, err := tx.Query(ctx, `SELECT jsonb_build_object('member_id',m.member_id,'account_id',a.id,'name',a.name,'role',m.role,'project_role',`+access.EffectiveProjectRoleSQL+`,'generation',m.generation,'version',m.version,'role_title',m.role_title,'responsibility',m.responsibility)
   FROM project_members m JOIN accounts a ON (m.tenant_key,m.app_id,m.account_id)=(a.tenant_key,a.app_id,a.id)
   WHERE (m.tenant_key,m.app_id,m.project_id)=($1,$2,$3) AND a.active AND m.role!='revoked'
   AND ($4='' OR m.role=$4 OR (`+access.EffectiveProjectRoleSQL+`)=$4) AND strpos(lower(a.name||' '||m.member_id||' '||m.role_title||' '||m.responsibility),lower($5))>0 ORDER BY m.member_id LIMIT 25 OFFSET $6`, k.args(a.String("role"), a.String("q"), (page-1)*25)...)
		if err != nil {
			return nil, err
		}
		items, err := collectToolItems(rows)
		if err == nil {
			items.(map[string]any)["project_roles"] = access.ProjectRoleDefinitions()
		}
		return items, err
	case "member_add", "member_set_role", "member_update", "member_remove":
		target := a.String("account_id")
		role := a.String("role")
		if role == "revoked" {
			return nil, errInput
		}
		if name == "member_remove" {
			role = "revoked"
		}
		var current, generation string
		err := tx.QueryRow(ctx, "SELECT role,generation FROM project_members WHERE "+projectWhere+" AND account_id=$4", k.args(target)...).Scan(&current, &generation)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if role == "manager" || current == "manager" {
			manager, err := s.roles.CheckInOrganizationMutation(ctx, tx, actor, "project.delegate", k.project)
			if err != nil {
				return nil, err
			}
			if !manager {
				return nil, errDenied
			}
		}
		if name == "member_add" {
			if current != "" && current != "revoked" {
				return nil, errConflict
			}
		} else {
			if current == "" || current == "revoked" {
				return nil, errDenied
			}
			if name != "member_update" && a.String("generation") != generation {
				return nil, errConflict
			}
		}
		in := memberChange{Role: role}
		if access.IsProjectRole(role) {
			in.ProjectRole = role
			in.Role = ""
		}
		if a.String("project_role") != "" {
			in.ProjectRole = a.String("project_role")
			in.Role = ""
		}
		if name == "member_add" {
			in.Expected = new(int64)
		}
		if name == "member_update" {
			in.Expected = &version
		}
		raw, _ := json.Marshal(a)
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, errInput
		}
		if access.IsProjectRole(in.Role) {
			in.ProjectRole = in.Role
			in.Role = ""
		}
		if name == "member_remove" {
			in.Role = "revoked"
			in.ProjectRole = ""
		}
		if name == "member_add" && in.ProjectRole != "" {
			x := access.RoleProjectMember
			in.ExpectedProjectRole = &x
		}
		if name == "member_add" && current == "revoked" {
			in.Expected = nil
		}
		return s.changeMember(ctx, k, actor, target, in)
	case "chat_list":
		if id := a.String("candidate_chat_id"); id != "" {
			if err := s.requireSettingsMutation(ctx, tx, actor, k.project); err != nil {
				return nil, err
			}
			if _, err := s.chat.ProjectGroupForMutation(ctx, tx, actor, id); err != nil {
				return nil, err
			}
			link, err := assignment(ctx, tx, actor, id)
			if err != nil {
				return nil, err
			}
			if link.ProjectID != "" && link.ProjectID != k.project {
				return nil, errDenied
			}
			return chatListCandidate{Assignment: link, ID: id}, nil
		}
		return s.visibleChats(ctx, actor, k.project)
	case "chat_bind", "chat_unbind", "chat_set_primary":
		id := a.String("chat_id")
		link, err := assignment(ctx, tx, actor, id)
		if err != nil {
			return nil, err
		}
		if link.ProjectID != k.project && (name != "chat_bind" || link.ProjectID != "") {
			return nil, errDenied
		}
		if name == "chat_set_primary" {
			return s.setPrimary(ctx, actor, k.project, id, version, a.Int("primary_version"))
		}
		next := k.project
		if name == "chat_unbind" {
			next = ""
		}
		return s.setAssignment(ctx, actor, id, next, version)
	case "meeting_mark":
		return s.markMeetingFile(ctx, k, actor, a.String("file_ref"))
	case "file_search", "file_get":
		if err := k.fileReadRange(ctx, tx, q, a); err != nil {
			return nil, err
		}
		if category := a.String("category"); category != "" {
			q.Set("category", category)
		}
		if name == "file_get" {
			q.Del("page")
			q.Set("file_ref", a.String("file_ref"))
		}
		view, err := s.sourcePanel(ctx, actor, k.project, "agent_files", q)
		if err != nil {
			return nil, err
		}
		if name == "file_get" {
			items := view.Data["items"].([]sourceSummary)
			if len(items) != 1 {
				return nil, errDenied
			}
			item := items[0]
			if item.FileID != 0 {
				result := map[string]any{"file": item, "authorized_path": fmt.Sprintf("/api/v1/feishu/files/%d?source_project=%s", item.FileID, url.QueryEscape(k.project)), "state": "unavailable"}
				if item.Status == "complete" && item.VersionID != nil {
					body, err := s.files.ProjectText(ctx, actor, k.project, item.FileID, *item.VersionID, int(page))
					if errors.Is(err, drive.ErrRevoked) {
						return nil, errDenied
					}
					if err != nil {
						return nil, err
					}
					result["body"], result["state"] = body, body.State
				}
				return result, nil
			}
			var excerpt, revision string
			var pages int
			err = tx.QueryRow(ctx, `SELECT substring(s.body FROM $7 FOR 1500), encode(sha256(convert_to(s.body,'UTF8')),'hex'),greatest(1,ceil(length(s.body)/1500.0)::int) FROM project_sources s JOIN project_source_readers r
   ON (r.tenant_key,r.app_id,r.project_id,r.kind,r.source_id)=(s.tenant_key,s.app_id,s.project_id,s.kind,s.id)
   WHERE (s.tenant_key,s.app_id,s.project_id,s.kind,s.id,r.account_id)=($1,$2,$3,$4,$5,$6)`, k.args(item.Kind, item.RefID, actor.AccountID, 1+(page-1)*1500)...).Scan(&excerpt, &revision, &pages)
			if err == nil && page > int64(pages) {
				return nil, errInput
			}
			state := "ready"
			if strings.TrimSpace(excerpt) == "" {
				state = "no_text"
			}
			return map[string]any{"file": item, "excerpt": excerpt, "revision": revision, "page": page, "pages": pages, "state": state}, err
		}
		return view, nil
	case "briefing_list":
		switch a.String("view") {
		case "", "period_with_directory":
		default:
			return nil, errInput
		}
		return k.authoredBriefs(ctx, tx, a.String("date_from"), a.String("date_to"), a.String("q"), page, a.String("view") == "period_with_directory")
	case "briefing_get":
		day := a.String("business_date")
		switch a.String("view") {
		case "":
			return k.dailyBrief(ctx, tx, day)
		case "version":
			if !validReportDate(day) {
				return nil, errInput
			}
			var stored int64
			err := tx.QueryRow(ctx, "SELECT coalesce(max(version),0) FROM project_daily_briefs WHERE "+projectWhere+" AND business_date=$4::text::date", k.args(day)...).Scan(&stored)
			return map[string]any{"business_date": day, "version": stored, "view": "version"}, err
		default:
			return nil, errInput
		}
	case "briefing_save":
		return k.saveDailyBrief(ctx, tx, actor, a.String("business_date"), a.String("title"), a.String("body"), version)
	case "daily_report_query":
		switch a.String("source") {
		case "", "reports":
		case "published":
			return s.publishedToolReports(ctx, k, actor, q)
		default:
			return nil, errInput
		}
		return s.reports(ctx, actor, k.project, q)
	case "task_search":
		rows, err := tx.Query(ctx, `SELECT jsonb_build_object('id',id,'task_code',`+taskCodeSQL+`,'title',title,'status',status,'version',version,'owner_member_id',owner_member_id)
   FROM project_tasks t JOIN project_short_codes c USING(tenant_key,app_id,project_id) WHERE `+projectWhere+` AND deleted_at IS NULL AND strpos(lower(title||' '||description||' '||`+taskCodeSQL+`),lower($4))>0 AND ($5='' OR status=$5) AND ($6='' OR owner_member_id=$6)
   ORDER BY id LIMIT 25 OFFSET $7`, k.args(q.Get("q"), q.Get("status"), q.Get("owner_member_id"), (page-1)*25)...)
		if err != nil {
			return nil, err
		}
		return collectToolItems(rows)
	case "task_get":
		return k.task(ctx, tx, a.String("task_id"), time.Now())
	case "task_create", "task_update", "task_transition":
		id := a.String("task_id")
		in := saveTask{Expected: version}
		if id != "" {
			old, err := k.task(ctx, tx, id, time.Now())
			if err != nil {
				return nil, err
			}
			in.taskFields = old.taskFields
		}
		if name == "task_update" && len(a) < 3 {
			return nil, errInput
		}
		raw, _ := json.Marshal(a)
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, errInput
		}
		for _, p := range []**string{&in.Owner, &in.Milestone, &in.Priority, &in.Start, &in.Due} {
			if *p != nil && **p == "" {
				*p = nil
			}
		}
		if name == "task_create" && in.Owner == nil {
			grant, err := s.roles.ProjectGrant(ctx, tx, actor, k.project)
			if err != nil {
				return nil, err
			}
			in.Owner = &grant.MemberID
		}
		result, err := s.saveTaskInput(ctx, k, id, actor, in)
		if err != nil {
			return nil, err
		}
		var saved storedTask
		if err = json.Unmarshal(result.(json.RawMessage), &saved); err != nil {
			return nil, err
		}
		return map[string]any{"id": saved.ID, "task_code": saved.TaskCode, "version": saved.Version, "status": saved.Status}, nil
	case "task_delete":
		return s.removeTask(ctx, k, a.String("task_id"), actor, deleteTaskInput{Expected: version, Reason: a.String("change_reason")})
	case "task_add_progress":
		// The outer tool ledger deduplicates this command. The task domain also requires its own key.
		var key string
		if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()::text").Scan(&key); err != nil {
			return nil, err
		}
		result, err := s.addProgress(ctx, k, a.String("task_id"), actor, progressInput{version, key, a.String("body")})
		if err != nil {
			return nil, err
		}
		var event activityEvent
		if err = json.Unmarshal(result.(json.RawMessage), &event); err != nil {
			return nil, err
		}
		return map[string]any{"id": event.ID, "task_id": a.String("task_id")}, nil
	}
	return s.runTaskBoardTool(ctx, k, actor, name, a)
}

// Published briefs expose the aggregate the channel actually delivered. A draft, a
// private note, or a receipt whose source has been withdrawn is never sufficient.
func (s *Service) publishedToolReports(ctx context.Context, k taskScope, actor identity.Principal, q url.Values) (any, error) {
	from, to := q.Get("date_from"), q.Get("date_to")
	if !validReportRange(from, to) {
		return nil, errInput
	}
	empty := map[string]any{"items": []any{}}
	var target string
	err := s.mutation.QueryRow(ctx, `SELECT l.chat_id FROM project_relay_settings c JOIN project_chat_links l
 ON (l.tenant_key,l.app_id,l.project_id,l.chat_id)=(c.tenant_key,c.app_id,c.project_id,c.target_chat_id)
 WHERE (c.tenant_key,c.app_id,c.project_id)=($1,$2,$3) AND c.public_submission_count`, k.args()...).Scan(&target)
	if errors.Is(err, pgx.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err = s.chat.ProjectGroupForMutation(ctx, s.mutation, actor, target); errors.Is(err, chat.ErrAccessLost) {
		return empty, nil
	} else if err != nil {
		return nil, err
	}
	page, _ := strconv.Atoi(q.Get("page"))
	rows, err := s.mutation.Query(ctx, `SELECT jsonb_build_object('source','published','business_date',r.business_date,'visible_submissions',r.visible_submissions,
 'run_id',r.id,'chat_id',r.target_chat_id,'message_id',m.message_id,'sent_at',m.sent_at)
 FROM project_briefing_runs r JOIN feishu_send_operations o ON (o.tenant_key,o.app_id,o.account_id,o.chat_id,o.operation_key)=(r.tenant_key,r.app_id,r.account_id,r.target_chat_id,'briefing:'||r.id)
 JOIN feishu_send_parts p ON (p.tenant_key,p.app_id,p.operation_key)=(o.tenant_key,o.app_id,o.operation_key)
 JOIN feishu_chat_messages m ON (m.tenant_key,m.app_id,m.chat_id,m.message_id)=(o.tenant_key,o.app_id,o.chat_id,p.message_id)
 WHERE (r.tenant_key,r.app_id,r.project_id,r.target_chat_id)=($1,$2,$3,$4) AND p.position=0 AND p.state='success' AND o.business_receipt IS NOT NULL
 AND NOT m.deleted AND (m.thread_id='' OR m.visible_in_chat) AND (nullif($5,'') IS NULL OR r.business_date>=nullif($5,'')::date)
 AND (nullif($6,'') IS NULL OR r.business_date<=nullif($6,'')::date) AND strpos(lower(m.search_text),lower($7))>0
 ORDER BY r.business_date DESC,r.id LIMIT 25 OFFSET $8`, k.args(target, from, to, q.Get("q"), (page-1)*25)...)
	if err != nil {
		return nil, err
	}
	return collectToolItems(rows)
}

func collectToolItems(rows pgx.Rows) (any, error) {
	items, err := pgx.CollectRows(rows, pgx.RowTo[json.RawMessage])
	return map[string]any{"items": items}, err
}
func fileRef(item sourceSummary) string {
	if item.FileID != 0 {
		return fmt.Sprintf("drive:%d", item.FileID)
	}
	return item.Kind + ":" + strings.TrimSpace(item.RefID)
}

func (k taskScope) toolReadLocation(ctx context.Context, tx pgx.Tx, a pmtools.Args) (*time.Location, error) {
	if zone := a.String("business_timezone"); zone != "" {
		loc, err := time.LoadLocation(zone)
		if zone == "Local" || err != nil {
			return nil, errInput
		}
		return loc, nil
	}
	return k.businessLocation(ctx, tx)
}

func (k taskScope) fileReadRange(ctx context.Context, tx pgx.Tx, q url.Values, a pmtools.Args) error {
	from, to := a.String("date_from"), a.String("date_to")
	if from == "" && to == "" {
		return nil
	}
	if !validReportRange(from, to) {
		return errInput
	}
	loc, err := k.toolReadLocation(ctx, tx, a)
	if err != nil {
		return err
	}
	if from != "" {
		start, _ := time.ParseInLocation(time.DateOnly, from, loc)
		q.Set("created_from", start.Format(time.RFC3339))
	}
	if to != "" {
		end, _ := time.ParseInLocation(time.DateOnly, to, loc)
		q.Set("created_before", end.AddDate(0, 0, 1).Format(time.RFC3339))
	}
	return nil
}
