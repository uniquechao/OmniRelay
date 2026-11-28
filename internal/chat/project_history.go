package chat

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// "verified" refers to the root conversation visible to the application.
// Thread-only messages and platform-invisible messages have other audiences.
type historyCoverage struct {
	State    string     `json:"state"`
	Audience string     `json:"audience"`
	Source   string     `json:"source"`
	From     *time.Time `json:"from,omitempty"`
	Before   *time.Time `json:"before,omitempty"`
}

func (s *Service) coverProjectHistory(ctx context.Context, tx pgx.Tx, id string, f ProjectMessageSearch) (historyCoverage, error) {
	res := historyCoverage{State: "index_only", Source: "local_archive", Audience: "application_visible_group_timeline"}
	var covered *time.Time
	var full, blocked bool
	err := tx.QueryRow(ctx, `SELECT covered_until,full_at IS NOT NULL,source_blocked FROM feishu_chat_sync
		WHERE (tenant_key,app_id,chat_id,thread_id)=($1,$2,$3,'')`, s.tenant, s.app, id).Scan(&covered, &full, &blocked)
	if errors.Is(err, pgx.ErrNoRows) {
		res.State = "no_sync_record"
	} else if err != nil {
		return res, err
	}
	if blocked {
		res.State = "incomplete"
	}
	if f.DateFrom == "" || f.DateTo == "" {
		return res, nil
	}
	from, err := time.ParseInLocation(time.DateOnly, f.DateFrom, f.Location)
	if err != nil {
		return res, err
	}
	last, err := time.ParseInLocation(time.DateOnly, f.DateTo, f.Location)
	if err != nil {
		return res, err
	}
	end := last.AddDate(0, 0, 1)
	now := time.Now()
	if f.GroupCutoff != nil {
		now = f.GroupCutoff.Add(time.Nanosecond)
	}
	if now.Before(end) {
		end = now.In(f.Location)
	}
	res.From, res.Before = &from, &end
	if !from.Before(end) {
		res.State = "outside_elapsed_period"
		return res, nil
	}
	scanFrom := from
	if full && !blocked && covered != nil {
		if !covered.Before(end) {
			res.State = "verified"
			return res, nil
		}
		// Overlap the last provider second. Message ID and recall precedence
		// in saveMessage make the overlap safe.
		if previous := covered.Add(-time.Second); previous.After(scanFrom) {
			scanFrom = previous
		}
	}
	// The callback holds the work and organization authorization locks.
	// Leave the remainder of a large backfill to the regular archive worker.
	if err := s.assertEnabled(ctx, tx); err != nil {
		return res, err
	}
	if err := s.ensureCursor(ctx, tx, id, ""); err != nil {
		return res, err
	}
	provider, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	cursor := ""
	seen := map[string]bool{}
	res.State, res.Source = "incomplete", "feishu_history"
	// Feishu's request boundaries have second precision. Apply the original
	// half-open local date range and exact intake cutoff again on every row.
	providerEnd := end.Truncate(time.Second)
	if providerEnd.Before(end) {
		providerEnd = providerEnd.Add(time.Second)
	}
	for pages := 0; pages < 20 && provider.Err() == nil; pages++ {
		page, err := s.source.History(provider, HistoryQuery{ChatID: id, Start: &scanFrom, End: &providerEnd, Cursor: cursor, Limit: 50})
		if errors.Is(err, ErrAccessLost) || errors.Is(err, ErrPartial) {
			return res, err
		}
		if err != nil {
			break
		}
		for _, msg := range page.Items {
			if msg.ChatID != id || msg.ID == "" || msg.SentAt.IsZero() {
				return res, ErrUnavailable
			}
			if msg.SentAt.Before(scanFrom) || !msg.SentAt.Before(end) {
				continue
			}
			msg.VisibleInChat = true
			if err := s.saveMessage(ctx, tx, msg); err != nil {
				return res, err
			}
			if msg.ThreadID != "" {
				if err := s.ensureCursor(ctx, tx, id, msg.ThreadID); err != nil {
					return res, err
				}
			}
		}
		if page.Next == "" {
			res.State = "verified"
			return res, nil
		}
		if seen[page.Next] {
			break
		}
		cursor = page.Next
		seen[cursor] = true
	}
	_, err = tx.Exec(ctx, `UPDATE feishu_chat_sync SET next_at=least(next_at,clock_timestamp())
		WHERE (tenant_key,app_id,chat_id,thread_id)=($1,$2,$3,'')`, s.tenant, s.app, id)
	return res, err
}

// Only first-party joins establish the provenance of a user command or an
// Agent reply. A human message or third-party application may contain work.
func (s *Service) projectMessageOrigins(ctx context.Context, tx pgx.Tx, id string, ids []string) (map[string]string, error) {
	rows, err := tx.Query(ctx, `SELECT m.id,m.origin FROM agent_group_work w
		 CROSS JOIN LATERAL (VALUES
			(CASE WHEN w.mode='group_reply' THEN w.message_id END,'project_agent_request'),
			(CASE WHEN w.state='sent' THEN w.platform_message_id END,'project_agent_reply')
		 ) m(id,origin)
		 WHERE (w.tenant_key,w.app_id,w.chat_id,w.channel)=($1,$2,$3,'feishu')
		 AND w.mode IN ('group_reply','group_notice') AND m.id=ANY($4::text[])`, s.tenant, s.app, id, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var msg, origin string
		if err := rows.Scan(&msg, &origin); err != nil {
			return nil, err
		}
		out[msg] = origin
	}
	return out, rows.Err()
}
