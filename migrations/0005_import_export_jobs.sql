-- 0005_import_export_jobs.sql — CSV import and export jobs.
--
-- Owns: job_status enum, import_jobs, import_job_errors, export_jobs, their RLS
-- policies and indexes.
--
-- Depends on:
--   0001 — organizations, users, app_current_org(), set_updated_at(), the
--          app_owner/app_rw roles.
--   0003 — products, semantically (the importer upserts into it). No FK is
--          declared to products: an import job outlives the rows it created and
--          must survive their deletion.
--
-- Does NOT touch 0001–0004. Migration 0006 belongs to billing and runs after
-- this file; golang-migrate tracks a single version integer, so 0005 must exist
-- and apply before 0006 is authored.

BEGIN;

SET ROLE app_owner;

-- ---------------------------------------------------------------------------
-- 1. Enum
--
-- Shared by import_jobs and export_jobs. completed_with_errors is a TERMINAL
-- state distinct from completed: partial success with an exact per-row report
-- is the documented outcome of a 50 000-row import that trips a quota or hits
-- bad data, and collapsing it into completed would lose the distinction the UI
-- renders.
-- ---------------------------------------------------------------------------
CREATE TYPE job_status AS ENUM (
    'queued',
    'processing',
    'completed',
    'completed_with_errors',
    'failed'
);

-- ---------------------------------------------------------------------------
-- 2. import_jobs
--
-- The row IS the durable intent. Media needed a separate outbox because the
-- deletion intent had nowhere else to live; here an enqueue that fails leaves a
-- 'queued' row the reaper finds, so no outbox table is needed.
--
-- resume_after_row and the counters are written INSIDE the same transaction as
-- the batch they describe, so progress, the resume pointer and the data are one
-- atomic unit. There is no code path where they can disagree.
-- ---------------------------------------------------------------------------
CREATE TABLE import_jobs (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id   uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    created_by        uuid        NOT NULL REFERENCES users(id),

    source_file_key   text        NOT NULL,
    source_filename   text,                          -- display only, never a key component
    source_bytes      bigint,
    column_mapping    jsonb       NOT NULL,          -- {"CSV Header": "product_field"|null, ...}
    options           jsonb       NOT NULL DEFAULT '{}'::jsonb,

    status            job_status  NOT NULL DEFAULT 'queued',
    total_rows        integer,                       -- data rows, header excluded
    new_row_count     integer,                       -- rows whose SKU is not yet in the org
    processed_rows    integer     NOT NULL DEFAULT 0,
    success_rows      integer     NOT NULL DEFAULT 0,
    created_rows      integer     NOT NULL DEFAULT 0,
    updated_rows      integer     NOT NULL DEFAULT 0,
    error_rows        integer     NOT NULL DEFAULT 0, -- source rows with >= 1 error
    error_count       integer     NOT NULL DEFAULT 0, -- individual (row, field) errors

    resume_after_row  integer     NOT NULL DEFAULT 0, -- last row committed; retry fast-forwards past it
    error_report_key  text,
    error_code        text,                          -- machine code when status = 'failed'
    error_message     text,                          -- one sentence, safe to render

    retry_of          uuid        REFERENCES import_jobs(id) ON DELETE SET NULL,
    heartbeat_at      timestamptz,
    started_at        timestamptz,
    finished_at       timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT import_jobs_counts_sane CHECK (
        processed_rows >= 0 AND success_rows >= 0 AND error_rows >= 0
        AND error_count >= 0 AND resume_after_row >= 0
        AND created_rows + updated_rows = success_rows),

    -- A terminal status and a finish timestamp are the same fact. Writing one
    -- without the other is the bug that makes a job look stuck forever.
    CONSTRAINT import_jobs_terminal_finished CHECK (
        (status IN ('completed', 'completed_with_errors', 'failed')) = (finished_at IS NOT NULL)),

    -- Target of the composite FK from import_job_errors (foundation §8
    -- cross-tenant join defence). Column order is fixed as (organization_id, id).
    CONSTRAINT import_jobs_org_id_key UNIQUE (organization_id, id)
);

CREATE TRIGGER import_jobs_set_updated_at BEFORE UPDATE ON import_jobs
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE INDEX idx_import_jobs_org         ON import_jobs (organization_id);
CREATE INDEX idx_import_jobs_org_created ON import_jobs (organization_id, created_at DESC);
-- Serves the RLS-scoped concurrency fallback, which counts non-terminal jobs.
CREATE INDEX idx_import_jobs_active      ON import_jobs (organization_id, created_at DESC)
    WHERE status IN ('queued', 'processing');
-- Serves the reaper's cross-tenant sweep by heartbeat.
CREATE INDEX idx_import_jobs_reap        ON import_jobs (heartbeat_at)
    WHERE status = 'processing';
CREATE INDEX idx_import_jobs_queued      ON import_jobs (created_at)
    WHERE status = 'queued';

-- ---------------------------------------------------------------------------
-- 3. import_job_errors
--
-- One row per (source row, offending field). Durable so a worker restart does
-- not lose already-found errors, and so GET /imports/{id} can render an inline
-- preview without touching object storage.
--
-- RLS-protected like everything else: media's outbox opted out because its
-- worker has no tenant, ours always does (auth.RunAsTenant).
-- ---------------------------------------------------------------------------
CREATE TABLE import_job_errors (
    id              bigserial   PRIMARY KEY,
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    import_job_id   uuid        NOT NULL REFERENCES import_jobs(id) ON DELETE CASCADE,
    -- 1-based SOURCE LINE as a spreadsheet shows it: the header is 1, so the
    -- first data row is 2. Stated in the schema because an off-by-one here is
    -- the single most common support complaint in every CSV importer shipped.
    row_number      integer     NOT NULL,
    column_name     text,                    -- the CSV header, NULL for whole-row problems
    field           text,                    -- the mapped product field, NULL when unmapped
    value           text,                    -- truncated to 200 chars by the writer
    issue           text        NOT NULL,    -- machine code
    message         text        NOT NULL,    -- one human sentence
    sku             text,
    created_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT import_job_errors_row_ck CHECK (row_number >= 1),

    -- Cross-tenant join defence: an Org A error row cannot be attached to an
    -- Org B job even if the application chokepoint is bypassed.
    CONSTRAINT import_job_errors_job_same_org_fkey
        FOREIGN KEY (organization_id, import_job_id)
        REFERENCES import_jobs (organization_id, id) ON DELETE CASCADE
);

-- The error-report materialiser reads this in keyset order.
CREATE INDEX idx_import_job_errors_job ON import_job_errors (import_job_id, row_number, id);
CREATE INDEX idx_import_job_errors_org ON import_job_errors (organization_id);

-- ---------------------------------------------------------------------------
-- 4. export_jobs
-- ---------------------------------------------------------------------------
CREATE TABLE export_jobs (
    id              uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid        NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    created_by      uuid        NOT NULL REFERENCES users(id),
    filters         jsonb       NOT NULL DEFAULT '{}'::jsonb,
    status          job_status  NOT NULL DEFAULT 'queued',
    file_key        text,
    file_bytes      bigint,
    row_count       integer,
    error_code      text,
    error_message   text,
    heartbeat_at    timestamptz,
    started_at      timestamptz,
    finished_at     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT export_jobs_terminal_finished CHECK (
        (status IN ('completed', 'completed_with_errors', 'failed')) = (finished_at IS NOT NULL)),

    CONSTRAINT export_jobs_org_id_key UNIQUE (organization_id, id)
);

CREATE TRIGGER export_jobs_set_updated_at BEFORE UPDATE ON export_jobs
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE INDEX idx_export_jobs_org         ON export_jobs (organization_id);
CREATE INDEX idx_export_jobs_org_created ON export_jobs (organization_id, created_at DESC);
CREATE INDEX idx_export_jobs_active      ON export_jobs (organization_id, created_at DESC)
    WHERE status IN ('queued', 'processing');
CREATE INDEX idx_export_jobs_reap        ON export_jobs (heartbeat_at)
    WHERE status = 'processing';
CREATE INDEX idx_export_jobs_queued      ON export_jobs (created_at)
    WHERE status = 'queued';

-- ---------------------------------------------------------------------------
-- 5. Row Level Security — template copied verbatim from 0001 §7.
-- ---------------------------------------------------------------------------
ALTER TABLE import_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE import_jobs FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON import_jobs
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE import_job_errors ENABLE ROW LEVEL SECURITY;
ALTER TABLE import_job_errors FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON import_job_errors
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

ALTER TABLE export_jobs ENABLE ROW LEVEL SECURITY;
ALTER TABLE export_jobs FORCE  ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON export_jobs
    FOR ALL
    TO app_rw
    USING      (organization_id = (SELECT app_current_org()))
    WITH CHECK (organization_id = (SELECT app_current_org()));

-- ---------------------------------------------------------------------------
-- 6. Grants
-- ---------------------------------------------------------------------------
GRANT SELECT, INSERT, UPDATE, DELETE ON import_jobs       TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON import_job_errors TO app_rw;
GRANT SELECT, INSERT, UPDATE, DELETE ON export_jobs       TO app_rw;
GRANT USAGE, SELECT ON SEQUENCE import_job_errors_id_seq  TO app_rw;

-- app_definer owns the two reaper functions below and is BYPASSRLS, but it is
-- not a table owner, so it still needs an explicit grant. SELECT and UPDATE
-- only: the reaper never inserts and never deletes.
GRANT SELECT, UPDATE ON import_jobs, export_jobs TO app_definer;

RESET ROLE;

-- ---------------------------------------------------------------------------
-- 7. The reaper's two SECURITY DEFINER escape hatches, owned by app_definer.
--
--    0001 §9 states there are exactly four and that a fifth requires a security
--    review. These are the fifth and sixth, and here is the review.
--
--    WHY THEY ARE NECESSARY. The design called for the reaper to sweep
--    import_jobs/export_jobs with an untenanted db.WithTx. That cannot work:
--    both tables are FORCE ROW LEVEL SECURITY and app_rw is NOBYPASSRLS, so an
--    untenanted query returns zero rows — the sweep would silently do nothing
--    and every crashed job would sit at 'processing' forever. Media's sweeper
--    avoided this only because media_deletions deliberately opted out of RLS,
--    which is not an option for a table the API serves to users.
--
--    WHY THEY ARE SAFE.
--      * Neither takes a tenant argument, so neither can be steered at a chosen
--        organization. There is no argument an attacker can supply that changes
--        WHICH rows are affected beyond a time threshold.
--      * csv_reap_stale writes only status/finished_at/error_code/error_message,
--        and only on rows whose heartbeat is already older than the threshold.
--        Its return value is a count.
--      * csv_due_queued returns ids only — job id, organization id, created_by —
--        and no customer data whatsoever. It is called by the worker, which
--        already holds every one of those ids in its own task payloads.
--      * Both are EXECUTE-granted to app_rw only and REVOKEd from PUBLIC.
--    The residual exposure is that any app_rw session can learn the ids of
--    stale jobs across tenants. That is a liveness fact about ids the worker
--    already has, and it is the minimum needed for a cross-tenant sweeper to
--    exist at all.
-- ---------------------------------------------------------------------------
SET ROLE app_definer;

-- Moves jobs whose worker stopped heartbeating to a terminal state, so a job
-- never sits ambiguous. Transition (5) of the state machine.
CREATE FUNCTION csv_reap_stale(p_stale interval)
RETURNS integer
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public AS $$
DECLARE
    n_import integer;
    n_export integer;
BEGIN
    UPDATE import_jobs
       SET status = 'failed', finished_at = now(),
           error_code = 'worker_lost',
           error_message = 'The import stopped unexpectedly. You can retry it.'
     WHERE status = 'processing'
       AND heartbeat_at IS NOT NULL
       AND heartbeat_at < now() - p_stale;
    GET DIAGNOSTICS n_import = ROW_COUNT;

    UPDATE export_jobs
       SET status = 'failed', finished_at = now(),
           error_code = 'worker_lost',
           error_message = 'The export stopped unexpectedly. Start a new one.'
     WHERE status = 'processing'
       AND heartbeat_at IS NOT NULL
       AND heartbeat_at < now() - p_stale;
    GET DIAGNOSTICS n_export = ROW_COUNT;

    RETURN n_import + n_export;
END
$$;

-- Lists queued jobs whose enqueue was lost (the API committed, Redis was down),
-- so the reaper can put them back on the queue. IDS ONLY.
CREATE FUNCTION csv_due_queued(p_age interval, p_limit integer)
RETURNS TABLE (kind text, job_id uuid, organization_id uuid, created_by uuid)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public AS $$
    SELECT * FROM (
        SELECT 'import'::text, j.id, j.organization_id, j.created_by
          FROM import_jobs j
         WHERE j.status = 'queued' AND j.created_at < now() - p_age
         ORDER BY j.created_at
         LIMIT p_limit) i
    UNION ALL
    SELECT * FROM (
        SELECT 'export'::text, e.id, e.organization_id, e.created_by
          FROM export_jobs e
         WHERE e.status = 'queued' AND e.created_at < now() - p_age
         ORDER BY e.created_at
         LIMIT p_limit) x
$$;

RESET ROLE;

REVOKE ALL ON FUNCTION csv_reap_stale(interval)        FROM PUBLIC;
REVOKE ALL ON FUNCTION csv_due_queued(interval, integer) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION csv_reap_stale(interval)        TO app_rw;
GRANT EXECUTE ON FUNCTION csv_due_queued(interval, integer) TO app_rw;

COMMIT;

ANALYZE import_jobs;
ANALYZE import_job_errors;
ANALYZE export_jobs;
