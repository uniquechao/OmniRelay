package group

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/routing"
)

func projectQuestionTime(ctx context.Context, tx pgx.Tx, workID string) (time.Time, error) {
	var received time.Time
	var zone string
	err := tx.QueryRow(ctx, `SELECT least(coalesce(w.asked_at,w.group_asked_at),w.deadline-interval '10 minutes'),coalesce(b.business_timezone,'Asia/Shanghai')
 FROM agent_group_work w LEFT JOIN project_task_boards b USING(tenant_key,app_id,project_id) WHERE w.id=$1 FOR UPDATE OF w`, workID).Scan(&received, &zone)
	if err != nil {
		return time.Time{}, err
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return time.Time{}, err
	}
	return received.In(loc), nil
}

func (s *Service) bindEvidencePeriod(ctx context.Context, tx pgx.Tx, w *work) error {
	p := w.Plan.EvidencePeriod
	if p.Timezone == "" {
		received, err := projectQuestionTime(ctx, tx, w.Work)
		if err != nil {
			return err
		}
		p.Timezone = received.Location().String()
		if err = resolveEvidenceDates(p, received); err != nil {
			return err
		}
		// Only the period is updated: confirmation and revision may have separate
		// ephemeral projections, which must never overwrite the original plan.
		if _, err = tx.Exec(ctx, `UPDATE agent_group_work SET semantic_plan=jsonb_set(semantic_plan,'{evidence_period}',$2::jsonb) WHERE id=$1`, w.Work, p); err != nil {
			return err
		}
	}
	return nil
}

func resolveEvidenceDates(p *routing.EvidencePeriod, received time.Time) error {
	if p.Kind == "range" {
		return nil
	}
	zone, err := time.LoadLocation(p.Timezone)
	if err != nil {
		return err
	}
	local := received.In(zone)
	year, month, day := local.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, zone)
	from, to := today, today
	switch p.Kind {
	case "day_before_yesterday", "yesterday", "today", "tomorrow", "day_after_tomorrow":
		offset := map[string]int{"day_before_yesterday": -2, "yesterday": -1, "today": 0, "tomorrow": 1, "day_after_tomorrow": 2}[p.Kind]
		from = today.AddDate(0, 0, offset)
		to = from
	case "this_week", "last_week":
		monday := today.AddDate(0, 0, -(int(today.Weekday())+6)%7)
		from = monday
		if p.Kind == "last_week" {
			from, to = monday.AddDate(0, 0, -7), monday.AddDate(0, 0, -1)
		}
	default:
		return fmt.Errorf("unsupported evidence period %q", p.Kind)
	}
	p.From, p.To = from.Format(time.DateOnly), to.Format(time.DateOnly)
	return nil
}
