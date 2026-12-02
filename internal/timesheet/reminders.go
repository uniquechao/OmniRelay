package timesheet

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/chat"
)

type Reminders struct {
	Service             *Service
	Tenant, App, Origin string
	Bot                 func(context.Context) (string, error)
	Send                func(context.Context, string, string, string, string) chat.DeliveryResult
}

func (w Reminders) Run(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		if err := w.pass(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("daily timesheet reminder pass failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w Reminders) pass(ctx context.Context) error {
	now := w.Service.now().In(businessZone)
	if now.Hour() < 19 || !w.Service.workday(now) {
		return nil
	}
	day := now.Format(dayLayout)
	botCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	bot, err := w.Bot(botCtx)
	cancel()
	if err != nil || bot == "" {
		return err
	}
	card := reminderCard(w.Origin, day)
	_, err = w.Service.DB.Exec(ctx, `UPDATE timesheet_reminders SET status='unknown',reason='receipt_unknown',updated_at=clock_timestamp()
		WHERE (tenant_key,app_id)=($1,$2) AND status='sending' AND updated_at<clock_timestamp()-interval '5 minutes'`, w.Tenant, w.App)
	if err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		if err = ctx.Err(); err != nil {
			return err
		}
		if w.Service.today() != day {
			return nil
		}
		account, recipient, request, err := w.claim(ctx, day)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		result := chat.DeliveryResult{State: "skipped"}
		var due bool
		err = w.Service.DB.QueryRow(ctx, `SELECT EXISTS(SELECT FROM timesheet_scopes s JOIN accounts a
			ON (a.tenant_key,a.app_id)=(s.tenant_key,s.app_id) AND a.id=ANY(s.selected)
			WHERE (s.tenant_key,s.app_id,a.id,a.open_id)=($1,$2,$3,$5) AND a.active AND NOT EXISTS(
			SELECT FROM timesheet_reports r WHERE (r.tenant_key,r.app_id,r.account_id,r.work_date)=($1,$2,$3,$4::text::date)
			AND r.submitted_at IS NOT NULL))`, w.Tenant, w.App, account, day, recipient).Scan(&due)
		if err != nil {
			return err
		}
		if due {
			sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			result = w.Send(sendCtx, recipient, bot, card, request)
			cancel()
		}
		switch result.State {
		case "success":
			result.State = "sent"
		case "failed", "unknown", "skipped":
		default:
			result.State = "unknown"
		}
		finalize, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		_, err = w.Service.DB.Exec(finalize, `UPDATE timesheet_reminders SET status=$5,reason=$6,message_id=$7,updated_at=clock_timestamp()
			WHERE (tenant_key,app_id,account_id,work_date)=($1,$2,$3,$4::text::date) AND status='sending'`,
			w.Tenant, w.App, account, day, result.State, result.Reason, result.MessageID)
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

func (w Reminders) claim(ctx context.Context, day string) (account, recipient, request string, err error) {
	err = w.Service.DB.QueryRow(ctx, `WITH candidate AS (
		SELECT a.id,a.open_id FROM timesheet_scopes s JOIN accounts a ON (a.tenant_key,a.app_id)=(s.tenant_key,s.app_id) AND a.id=ANY(s.selected)
		LEFT JOIN timesheet_reports r ON (r.tenant_key,r.app_id,r.account_id,r.work_date)=(a.tenant_key,a.app_id,a.id,$3::text::date)
		LEFT JOIN timesheet_reminders m ON (m.tenant_key,m.app_id,m.account_id,m.work_date)=(a.tenant_key,a.app_id,a.id,$3::text::date)
		WHERE (s.tenant_key,s.app_id)=($1,$2) AND a.active AND a.open_id LIKE 'ou\_%' ESCAPE '\' AND r.submitted_at IS NULL
		AND (m.account_id IS NULL OR (m.status='failed' AND m.attempts<4 AND m.reason IN ('delivery_unavailable','platform_rate_limited')
			AND m.updated_at<clock_timestamp()-interval '2 minutes'))
		ORDER BY a.id LIMIT 1
	), claimed AS (
		INSERT INTO timesheet_reminders (tenant_key,app_id,account_id,work_date,status)
		SELECT $1,$2,id,$3::text::date,'sending' FROM candidate
		ON CONFLICT(tenant_key,app_id,account_id,work_date) DO UPDATE
		SET status='sending',attempts=timesheet_reminders.attempts+1,updated_at=clock_timestamp(),reason=''
		WHERE timesheet_reminders.status='failed' AND timesheet_reminders.attempts<4
			AND timesheet_reminders.reason IN ('delivery_unavailable','platform_rate_limited')
			AND timesheet_reminders.updated_at<clock_timestamp()-interval '2 minutes'
		RETURNING account_id,request_id
	) SELECT claimed.account_id,candidate.open_id,claimed.request_id FROM claimed JOIN candidate ON candidate.id=claimed.account_id`,
		w.Tenant, w.App, day).Scan(&account, &recipient, &request)
	return
}

func reminderCard(origin, day string) string {
	link := origin + "/#/timesheets/h5?day=" + day
	text := func(content string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": content}
	}
	card := map[string]any{
		"config": map[string]bool{"wide_screen_mode": true},
		"header": map[string]any{"template": "blue", "title": text("填写工作日报")},
		"elements": []any{
			map[string]any{"tag": "div", "text": text(day + " 的工作日报待填写。")},
			map[string]any{"tag": "action", "actions": []any{map[string]any{"tag": "button", "text": text("填写日报"), "type": "primary", "url": link}}},
		},
	}
	body, _ := json.Marshal(card)
	return string(body)
}
