package timesheet

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

type submission struct {
	Day     string  `json:"day"`
	Version int64   `json:"version"`
	Channel string  `json:"channel"`
	Entries []draft `json:"entries"`
}

const reportKey = `tenant_key=$1 AND app_id=$2 AND account_id=$3 AND work_date=$4`

func (s *Service) saveReport(ctx context.Context, actor identity.Principal, input submission, submit bool) (report, error) {
	out := report{}
	day, err := parseDay(input.Day)
	if err != nil || input.Version < 0 || len(input.Entries) == 0 || len(input.Entries) > 30 ||
		(input.Channel != "web" && input.Channel != "feishu") {
		return out, errInput
	}
	if input.Day > s.today() || !s.workday(day) {
		return out, errExempt
	}
	total := 0
	for i := range input.Entries {
		if err := normalize(&input.Entries[i], submit); err != nil {
			return out, err
		}
		total += input.Entries[i].Units
	}
	if total > maxUnits {
		return out, errCapacity
	}
	args := []any{actor.TenantKey, actor.AppID, actor.AccountID, day}
	err = s.Roles.WithOrganizationMutation(ctx, func(tx pgx.Tx) error {
		if err := activeAccount(ctx, tx, actor); err != nil {
			return err
		}
		due, err := required(ctx, tx, actor)
		if err != nil {
			return err
		}
		if !due {
			return errExempt
		}
		choices, err := s.projects(ctx, tx, actor, false)
		if err != nil {
			return err
		}
		projectIDs := make(map[string]bool, len(choices))
		for _, choice := range choices {
			projectIDs[choice.ID] = true
		}
		for _, line := range input.Entries {
			if line.ProjectID != "" && !projectIDs[line.ProjectID] {
				return errForbidden
			}
		}
		var version int64
		var submitted bool
		err = tx.QueryRow(ctx, `SELECT version,submitted_at IS NOT NULL FROM timesheet_reports WHERE `+reportKey+` FOR UPDATE`, args...).Scan(&version, &submitted)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if version != input.Version || submitted {
			return errConflict
		}
		var channel any
		var sentAt any
		status := "draft"
		if submit {
			channel = input.Channel
			sentAt = s.now()
			status = "pending"
		}
		if version == 0 {
			if _, err = tx.Exec(ctx, `INSERT INTO timesheet_reports (tenant_key,app_id,account_id,work_date,channel,submitted_at)
				VALUES ($1,$2,$3,$4,$5,$6)`, append(args, channel, sentAt)...); err != nil {
				return err
			}
		} else {
			if _, err = tx.Exec(ctx, `UPDATE timesheet_reports SET version=version+1,channel=$5,submitted_at=$6 WHERE `+reportKey, append(args, channel, sentAt)...); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `DELETE FROM timesheet_entries WHERE `+reportKey, args...); err != nil {
				return err
			}
		}
		preferred := ""
		for i, line := range input.Entries {
			if _, err = tx.Exec(ctx, `INSERT INTO timesheet_entries(tenant_key,app_id,account_id,work_date,position,project_id,units,work,plan,status)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, append(args, i, line.ProjectID, line.Units, line.Work, line.Plan, status)...); err != nil {
				return err
			}
			if line.ProjectID != "" {
				preferred = line.ProjectID
			}
		}
		if preferred != "" {
			if _, err = tx.Exec(ctx, `INSERT INTO timesheet_preferences VALUES ($1,$2,$3,$4)
				ON CONFLICT(tenant_key,app_id,account_id) DO UPDATE SET project_id=excluded.project_id`, actor.TenantKey, actor.AppID, actor.AccountID, preferred); err != nil {
				return err
			}
		}
		out, err = s.report(ctx, tx, actor, day)
		return err
	})
	return out, err
}

type correction struct {
	Day     string `json:"day"`
	Version int64  `json:"version"`
	ID      string `json:"id"`
	draft
}

func (s *Service) correct(ctx context.Context, actor identity.Principal, input correction) (report, error) {
	out := report{}
	day, err := parseDay(input.Day)
	if err != nil || input.Version < 1 || !validID(input.ID) {
		return out, errInput
	}
	if err = normalize(&input.draft, true); err != nil {
		return out, err
	}
	if !s.workday(day) || input.Day > s.today() {
		return out, errExempt
	}
	args := []any{actor.TenantKey, actor.AppID, actor.AccountID, day}
	err = s.Roles.WithOrganizationMutation(ctx, func(tx pgx.Tx) error {
		if err := activeAccount(ctx, tx, actor); err != nil {
			return err
		}
		var version int64
		err := tx.QueryRow(ctx, `SELECT version FROM timesheet_reports WHERE `+reportKey+` AND submitted_at IS NOT NULL FOR UPDATE`, args...).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return errForbidden
		}
		if err != nil {
			return err
		}
		if version != input.Version {
			return errConflict
		}
		var otherUnits int
		if err = tx.QueryRow(ctx, `SELECT coalesce(sum(units),0) FROM timesheet_entries WHERE `+reportKey+` AND id<>$5`, append(args, input.ID)...).Scan(&otherUnits); err != nil {
			return err
		}
		if otherUnits+input.Units > maxUnits {
			return errCapacity
		}
		tag, err := tx.Exec(ctx, `UPDATE timesheet_entries SET units=$7,work=$8,plan=$9,status='pending',version=version+1,updated_at=clock_timestamp()
			WHERE `+reportKey+` AND id=$5 AND project_id=$6 AND status='rejected'`, append(args, input.ID, input.ProjectID, input.Units, input.Work, input.Plan)...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errConflict
		}
		if _, err = tx.Exec(ctx, `UPDATE timesheet_reports SET version=version+1 WHERE `+reportKey, args...); err != nil {
			return err
		}
		out, err = s.report(ctx, tx, actor, day)
		return err
	})
	return out, err
}

type calendarDay struct {
	Day   string `json:"day"`
	Kind  string `json:"kind"`
	Units int    `json:"units"`
}

func (s *Service) calendar(ctx context.Context, tx pgx.Tx, actor identity.Principal, month time.Time) ([]calendarDay, error) {
	due, err := required(ctx, tx, actor)
	if err != nil {
		return nil, err
	}
	end := month.AddDate(0, 1, 0)
	rows, err := tx.Query(ctx, `SELECT e.work_date::text,sum(e.units),bool_and(e.status='approved'),bool_or(e.status='rejected'),bool_or(e.status='historical')
		FROM timesheet_entries e WHERE (e.tenant_key,e.app_id,e.account_id)=($1,$2,$3) AND e.work_date >= $4 AND e.work_date < $5 GROUP BY e.work_date`,
		actor.TenantKey, actor.AppID, actor.AccountID, month, end)
	if err != nil {
		return nil, err
	}
	type state struct {
		units                          int
		approved, rejected, historical bool
	}
	days := map[string]state{}
	for rows.Next() {
		var key string
		var value state
		if err = rows.Scan(&key, &value.units, &value.approved, &value.rejected, &value.historical); err != nil {
			rows.Close()
			return nil, err
		}
		days[key] = value
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := make([]calendarDay, 0, 31)
	today := s.today()
	for date := month; date.Before(end); date = date.AddDate(0, 0, 1) {
		day := date.Format(dayLayout)
		value := days[day]
		kind := "missing"
		switch {
		case !s.workday(date):
			kind = "off"
		case day > today:
			kind = "future"
		case value.approved:
			kind = "approved"
		case value.rejected:
			kind = "rejected"
		case value.historical:
			kind = "complete"
		case !due && value.units == 0:
			kind = "off"
		case value.units == maxUnits:
			kind = "complete"
		case value.units > 0:
			kind = "partial"
		}
		out = append(out, calendarDay{day, kind, value.units})
	}
	return out, nil
}

func activeAccount(ctx context.Context, db queryer, actor identity.Principal) error {
	var exists bool
	err := db.QueryRow(ctx, `SELECT EXISTS(SELECT FROM accounts WHERE (tenant_key,app_id,id)=($1,$2,$3)
		AND active AND open_id IS NOT DISTINCT FROM nullif($4,''))`, actorArgs(actor)...).Scan(&exists)
	if err != nil {
		return err
	}
	if !exists {
		return errForbidden
	}
	return nil
}
