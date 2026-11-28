package group

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/access"
	"github.com/uniquechao/OmniRelay/internal/agent/pmtools"
	"github.com/uniquechao/OmniRelay/internal/agentadmin"
	"github.com/uniquechao/OmniRelay/internal/identity"
	"github.com/uniquechao/OmniRelay/internal/project"
)

const groupBoardRead = "group_open_tasks"

func (w work) groupSources() bool {
	return w.Address.Mode == GroupReply && w.Plan.GroupReply != nil && w.Plan.GroupReply.Scope == "group" && (w.Plan.Mode == "read" || w.Plan.Mode == "draft")
}

// Resolve the group and cutoff from the admitted work after model arguments have
// passed the public schema. Store these effective arguments for the delivery check.
func (s *Service) groupReadArgs(ctx context.Context, tx pgx.Tx, w work, name string, args pmtools.Args) (string, pmtools.Args, error) {
	if !w.groupSources() {
		return name, args, nil
	}
	switch name {
	case "chat_search_messages", "task_board_get":
		if target := args.String("chat_id"); target != "" && target != w.Address.Chat {
			return "", nil, access.ErrForbidden
		}
		out := maps.Clone(args)
		if out == nil {
			out = pmtools.Args{}
		}
		out["chat_id"], _ = json.Marshal(w.Address.Chat)
		var cutoff time.Time
		if err := tx.QueryRow(ctx, "SELECT group_asked_at FROM agent_group_work WHERE id=$1", w.Work).Scan(&cutoff); err != nil {
			return "", nil, err
		}
		out["received_at"], _ = json.Marshal(cutoff.UTC())
		if name == "task_board_get" {
			if _, ok := out["page"]; !ok {
				out["page"] = json.RawMessage("1")
			}
			out["agent_role"], _ = json.Marshal(w.Role)
			var zone string
			if p := w.Plan.EvidencePeriod; p != nil {
				zone = p.Timezone
				out["date_from"], _ = json.Marshal(p.From)
				out["date_to"], _ = json.Marshal(p.To)
			} else if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT business_timezone FROM project_task_boards
				WHERE (tenant_key,app_id,project_id)=($1,$2,$3)),'Asia/Shanghai')`, s.Tenant, s.App, w.Scope.ProjectID).Scan(&zone); err != nil {
				return "", nil, err
			}
			out["business_timezone"], _ = json.Marshal(zone)
			out["message_id"], _ = json.Marshal(w.Address.Message)
			return groupBoardRead, out, nil
		}
		return project.GroupMessageRead, out, nil
	default:
		return name, args, nil
	}
}

func (s *Service) groupBoardProof(ctx context.Context, tx pgx.Tx, actor identity.Principal, projectID string, args pmtools.Args) (any, error) {
	ok, err := s.Roles.CheckInOrganizationMutation(ctx, tx, actor, "project.read", projectID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, access.ErrForbidden
	}
	if _, ok := args["received_at"]; ok {
		role := args.String("agent_role")
		if role != "project-pm" && role != "query" {
			return nil, access.ErrForbidden
		}
		scope := ""
		if role == "project-pm" {
			scope = projectID
		}
		cfg, err := agentadmin.Load(ctx, tx, actor.TenantKey, actor.AppID, scope, role)
		if err != nil {
			return nil, err
		}
		if !cfg.Enabled || cfg.Tools != nil && !slices.Contains(cfg.Tools, "task_board_get") {
			return nil, access.ErrForbidden
		}
		return s.groupBoardHistory(ctx, tx, actor, projectID, args)
	}
	// Recheck the original open-task text for receipts recorded before dated board reads.
	w := work{Actor: actor, Scope: Who{ProjectID: projectID}, Address: Envelope{Tenant: actor.TenantKey, App: actor.AppID, Mode: GroupReply, Chat: args.String("chat_id"), Project: projectID}}
	body, err := s.openGroupTasks(ctx, tx, w, false)
	return body.PlainText(), err
}
