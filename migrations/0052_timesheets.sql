CREATE TABLE timesheet_scopes (
    tenant_key text NOT NULL,
    app_id text NOT NULL,
    selected text[] NOT NULL,
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    updated_by text NOT NULL REFERENCES accounts(id),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_key, app_id)
);

CREATE TABLE timesheet_reports (
    tenant_key text NOT NULL,
    app_id text NOT NULL,
    account_id text NOT NULL,
    work_date date NOT NULL,
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    channel text CHECK (channel IN ('web', 'feishu', 'legacy')),
    submitted_at timestamptz,
    CHECK ((channel IS NULL) = (submitted_at IS NULL)),
    PRIMARY KEY (tenant_key, app_id, account_id, work_date),
    FOREIGN KEY (tenant_key, app_id, account_id) REFERENCES accounts(tenant_key, app_id, id)
);

CREATE TABLE timesheet_entries (
    id text PRIMARY KEY DEFAULT gen_random_uuid()::text,
    tenant_key text NOT NULL,
    app_id text NOT NULL,
    account_id text NOT NULL,
    work_date date NOT NULL,
    position integer NOT NULL CHECK (position >= 0),
    project_id text NOT NULL,
    units integer NOT NULL CHECK (units BETWEEN 0 AND 800),
    work text NOT NULL,
    plan text NOT NULL,
    status text NOT NULL CHECK (status IN ('draft', 'pending', 'approved', 'rejected', 'historical')),
    version bigint NOT NULL DEFAULT 1 CHECK (version > 0),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CHECK (status IN ('draft', 'historical') OR (project_id <> '' AND units > 0 AND work <> '' AND plan <> '')),
    CHECK (status <> 'historical' OR (project_id <> '' AND units = 0 AND plan = '')),
    UNIQUE (tenant_key, app_id, account_id, work_date, position),
    FOREIGN KEY (tenant_key, app_id, account_id, work_date) REFERENCES timesheet_reports ON DELETE CASCADE
);
CREATE INDEX timesheet_entries_review ON timesheet_entries(tenant_key, app_id, project_id, work_date, status) WHERE status <> 'draft';

INSERT INTO timesheet_reports(tenant_key, app_id, account_id, work_date, channel, submitted_at)
SELECT tenant_key, app_id, account_id, work_date, 'legacy', max(updated_at)
FROM project_member_reports
GROUP BY tenant_key, app_id, account_id, work_date;

INSERT INTO timesheet_entries(tenant_key, app_id, account_id, work_date, position, project_id, units, work, plan, status, version, updated_at)
SELECT tenant_key, app_id, account_id, work_date,
    row_number() OVER (PARTITION BY tenant_key, app_id, account_id, work_date ORDER BY project_id) - 1,
    project_id, 0, note, '', 'historical', version, updated_at
FROM project_member_reports;

DROP TABLE project_member_reports;

CREATE TABLE timesheet_review_events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    entry_id text NOT NULL REFERENCES timesheet_entries(id),
    actor_id text NOT NULL REFERENCES accounts(id),
    actor_name text NOT NULL,
    actor_role text NOT NULL CHECK (actor_role IN ('system_admin', 'manager')),
    kind text NOT NULL CHECK (kind IN ('comment', 'approved', 'rejected')),
    text text NOT NULL,
    CHECK (kind = 'approved' OR text <> ''),
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX timesheet_review_event_entry ON timesheet_review_events(entry_id,id);

CREATE TABLE timesheet_preferences (
    tenant_key text NOT NULL,
    app_id text NOT NULL,
    account_id text NOT NULL,
    project_id text NOT NULL,
    PRIMARY KEY (tenant_key, app_id, account_id),
    FOREIGN KEY (tenant_key, app_id, account_id) REFERENCES accounts(tenant_key, app_id, id)
);

CREATE TABLE timesheet_reminders (
    tenant_key text NOT NULL,
    app_id text NOT NULL,
    account_id text NOT NULL,
    work_date date NOT NULL,
    request_id text NOT NULL DEFAULT gen_random_uuid()::text,
    attempts integer NOT NULL DEFAULT 1 CHECK (attempts BETWEEN 1 AND 4),
    status text NOT NULL CHECK (status IN ('sending','sent','failed','unknown','skipped')),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    reason text NOT NULL DEFAULT '',
    message_id text NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_key, app_id, account_id, work_date),
    FOREIGN KEY (tenant_key, app_id, account_id) REFERENCES accounts(tenant_key, app_id, id)
);
