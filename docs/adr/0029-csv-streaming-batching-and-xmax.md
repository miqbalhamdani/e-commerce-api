# 0029 — CSV import streams, batches 500 rows, and discriminates create from update with `xmax = 0`

- **Status:** Accepted
- **Date:** 2026-08-12
- **Traceability:** csv design outcomes **V3**, **V4**; findings **S2**, **S3**; `e-commerce-api/importer/scanner.go`, `e-commerce-api/importer/store.go:664–705`; IMP-T05

## Context

IMP-T05 requires 50 000 rows imported in under 10 minutes with RSS below 512 MB,
and the wizard must report, per job, how many products were **created** versus
**updated**. Two constraints fight the obvious implementation:

- **Reading the file into memory** to parse it puts the whole upload — plus the
  parsed representation — in the heap, which does not survive a 50 000-row file
  on a shared worker.
- **Knowing whether a row was an insert or an update** normally means a
  `SELECT` before the write (a second round trip per row, and a race), or an
  application-side set difference (which is the same read).

## Decision

### Streaming, not buffering

`GetStream` → a 64 KiB `bufio.Reader` → `encoding/csv` with **`ReuseRecord =
true`** → a 500-row batch slice that is reset, never grown. Steady-state heap is
about **10 MiB per job** regardless of file size.

`ReuseRecord` is load-bearing, not a micro-optimisation: without it Go allocates
a fresh `[]string` per row, which is the allocation that scales with the file.
It also creates the trap that every value escaping a row **must be copied**, and
the code says so at each of the three places it matters (header capture, the
per-row copy in the scan loop, validation). `scanner_test.go` asserts that
`csv.Reader` genuinely reuses the slice, so the property cannot silently regress.

### 500-row batches with `xmax = 0`

Each batch is one `INSERT … ON CONFLICT … RETURNING id, lower(sku::text),
(xmax = 0) AS inserted`.

`xmax` is zero on a freshly inserted tuple and non-zero on one produced by the
`DO UPDATE` path, so **one statement returns both the write and whether it was a
create** — no pre-read, no race, no second round trip.

### Durable per-row errors

Migration 0005 ships a **third** table, `import_job_errors` (V3). It survives a
worker restart, and it is what makes both the streamed error report and the
inline `error_preview` possible without holding errors in memory. `0005` also
adds `resume_after_row` / `heartbeat_at` for IMP-T08 and a `status` guard clause
that makes asynq's at-least-once delivery safe.

## The bug that only a real-scale run could find

The first implementation looked up existing SKUs with
`sku = ANY($1::citext[])`. At 500 keys against a small table this is fine. At
5 000 keys against a **50 000-product catalogue** the planner compares every
product against every array element, and the query blew the 15 s
`statement_timeout`.

Replaced with a join against `unnest()`, which the planner turns into 5 000 index
probes.

**This is the argument for insisting on the real scale run.** IMP-T05 is gated
behind `//go:build csvscale` and was **actually executed**: 50 000 rows in
**4.226 s, peak heap 9.3 MiB**. The default suite runs the identical code path at
5 000 rows under a 128 MiB ceiling.

One sharp constraint is stated in that test's doc comment rather than hidden: the
50k run **must be an update run**. No shipped plan allows more than 10 000
products, so a 50 000-row *create* is refused at admission by IMP-T07's own quota
check.

## Alternatives considered

- **`COPY` into a staging table, then merge.** Rejected: it needs a per-job
  temporary table, gives up per-row error attribution (which the wizard's whole
  step-4 UI is built on), and does not answer the create/update question either.
- **Row-at-a-time upsert.** Rejected: 50 000 round trips.
- **A pre-`SELECT` of existing SKUs to classify.** Rejected: a second read per
  batch and a TOCTOU window against concurrent edits, for information the write
  already knows.
- **Larger batches.** 500 is the point where the statement stays inside
  `statement_timeout` on the slowest realistic catalogue while keeping the batch
  slice small; the value is a constant with that reasoning attached.

## Consequences

- Memory is flat in file size, so the per-job cap is set by the 5-concurrent-jobs
  limit (a self-healing Redis ZSET with an RLS-scoped SQL fallback, V5), not by
  upload size.
- `ReuseRecord` is a permanent hazard for anyone editing the scan loop. Any new
  field read out of a record must be copied. The three existing copy sites are
  commented; a fourth must be too.
- The `(xmax = 0)` trick is PostgreSQL-specific and depends on the upsert staying
  a single statement. Splitting it into an `INSERT` and an `UPDATE` would silently
  break the create/update counts the wizard reports.
- A quota-halted import gets a job-level `error_code: "plan_limit_reached"` — a
  sixth code beyond the five the design named.
