package group

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/project"
)

// The model selects business facts. Only task and message identifiers actually
// returned to this work can support a line in a shared period brief.
func groupBriefReferences(tool string, raw json.RawMessage) []string {
	var refs []string
	switch tool {
	case groupBoardRead:
		type entry struct {
			Code          string `json:"task_code"`
			Title         string `json:"title"`
			TitleAtCutoff string `json:"title_at_cutoff"`
		}
		var board struct {
			Snapshot []entry `json:"snapshot"`
			Changes  []entry `json:"period_changes"`
		}
		if json.Unmarshal(raw, &board) != nil {
			return nil
		}
		for _, item := range append(board.Snapshot, board.Changes...) {
			ref := item.Code
			if ref == "" {
				ref = item.Title
			}
			if ref == "" {
				ref = item.TitleAtCutoff
			}
			if ref != "" {
				refs = append(refs, "task:"+ref)
			}
		}
	case project.GroupMessageRead:
		var page struct {
			Items []struct{ ID, Text, Provenance string }
		}
		if json.Unmarshal(raw, &page) != nil {
			return nil
		}
		for _, item := range page.Items {
			// A member may volunteer a real outcome in the same message as a request.
			// Our own delivery receipt adds no independent evidence of that outcome.
			if item.ID != "" && item.Text != "" && item.Provenance != "project_agent_reply" {
				refs = append(refs, "message:"+item.ID)
			}
		}
	}
	return refs
}

func (s *Service) groupBriefText(ctx context.Context, tx pgx.Tx, w work, answer string) (string, bool, error) {
	var result struct {
		Facts *[]struct{ Source, Ref, Text string } `json:"facts"`
	}
	raw := strings.TrimSpace(answer)
	if strings.HasPrefix(raw, "```json") && strings.HasSuffix(raw, "```") {
		raw = strings.TrimSpace(raw[7 : len(raw)-3])
	}
	const unverified = "本次未能核实简报中的业务事项，暂时无法成稿。"
	if json.Unmarshal([]byte(raw), &result) != nil || result.Facts == nil {
		return unverified, false, nil
	}
	rows, err := tx.Query(ctx, `SELECT citations FROM agent_project_tool_reads WHERE work_id=$1 AND tool IN ($2,$3)`, w.Work, groupBoardRead, project.GroupMessageRead)
	if err != nil {
		return "", false, err
	}
	pages, err := pgx.CollectRows(rows, pgx.RowTo[[]string])
	if err != nil {
		return "", false, err
	}
	if len(pages) == 0 {
		return "本次未取得可核实的项目资料，暂时无法生成简报。", false, nil
	}
	available := map[string]bool{}
	for _, page := range pages {
		for _, ref := range page {
			available[ref] = true
		}
	}
	var lines []string
	seen := map[string]bool{}
	for _, fact := range *result.Facts {
		line := strings.Join(strings.Fields(fact.Text), " ")
		if line != "" && !seen[line] && available[fact.Source+":"+fact.Ref] {
			lines = append(lines, line)
			seen[line] = true
		}
	}
	if len(lines) == 0 {
		if len(*result.Facts) > 0 {
			return unverified, false, nil
		}
		lines = append(lines, "在已查阅的资料中，未找到本期可核实的项目进展。")
	}
	p := w.Plan.EvidencePeriod
	period := p.From
	if p.To != p.From {
		period += " 至 " + p.To
	}
	return "# 项目简报（" + period + "）\n\n" + strings.Join(lines, "\n"), true, nil
}
