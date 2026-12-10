-- Read-only metrics report for the #3089 later-rounds review model trial.
--
-- Compares the trial cohort against all other repositories for:
--   1. Rounds per PR
--   2. Per-round approval rate (bucketed by persisted review_routing_round and
--      executed_model recorded at successful delivery - jobs lacking either are
--      reported as 'unknown', never reconstructed or guessed)
--   3. Post-merge review open P0/P1 findings on those PRs (folded per finding
--      UID in ledger insertion order before filtering for open P0/P1)
--
-- Usage (read-only against the live DB):
--   sqlite3 -header -column -readonly ~/.gitmoot/gitmoot.db < scripts/review-round-trial-metrics.sql
--
-- Adjust the date window and trial repository list once in the TEMP VIEWs
-- below - all three report statements read from these single inputs.

-- The window is the trial's actual activation interval, half-open
-- [since_utc, until_utc): the trial config went live at 2026-12-10T05:06:02Z
-- and the owner shortened it to three days (jarvis note 648788), so it ends
-- at 2026-12-13T05:06:02Z. A calendar-day window would count reviews from
-- before activation or after the restore as trial rounds (#3122).
DROP VIEW IF EXISTS temp.trial_report_params;
CREATE TEMP VIEW trial_report_params AS
SELECT
    '2026-12-10 05:06:02' AS since_utc,
    '2026-12-13 05:06:02' AS until_utc;

DROP VIEW IF EXISTS temp.trial_report_repos;
CREATE TEMP VIEW trial_report_repos AS
SELECT 'jerryfane/energy-finance-map' AS repo
UNION ALL SELECT 'themartianapp/tandem'
UNION ALL SELECT 'jerryfane/anysandbox';

-- Reviews whose verdict settled before until_utc: the latest 'succeeded'
-- event of the job is before the cutoff. Enqueue time places a review in the
-- window, and this keeps a verdict that settles after the cutoff out of a
-- closed window, so re-running the report later cannot change it (#3121).
DROP VIEW IF EXISTS temp.trial_report_settled_reviews;
CREATE TEMP VIEW trial_report_settled_reviews AS
SELECT e.job_id
FROM job_events e, temp.trial_report_params p
WHERE e.kind = 'succeeded'
GROUP BY e.job_id
HAVING MAX(julianday(e.created_at)) < julianday(MAX(p.until_utc));

-- 1. Rounds per PR (trial vs other)
-- Number distinct reviewed heads over the full PR history up to until_utc,
-- then keep PRs that had at least one pre-merge verdict inside
-- [since_utc, until_utc).
WITH pre_merge_heads AS (
    SELECT
        lower(j.repo) AS repo,
        j.pull_request,
        lower(trim(json_extract(j.payload, '$.head_sha'))) AS head_sha,
        MAX(CASE WHEN j.created_at >= p.since_utc THEN 1 ELSE 0 END) AS in_window
    FROM jobs j, temp.trial_report_params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.id IN (SELECT job_id FROM temp.trial_report_settled_reviews)
      AND j.pull_request > 0
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 0
      AND trim(COALESCE(json_extract(j.payload, '$.result.decision'), '')) IN ('approved', 'changes_requested')
      AND trim(COALESCE(json_extract(j.payload, '$.head_sha'), '')) != ''
    GROUP BY lower(j.repo), j.pull_request, lower(trim(json_extract(j.payload, '$.head_sha')))
),
pr_rounds AS (
    SELECT
        repo,
        pull_request,
        CASE
            WHEN repo IN (SELECT repo FROM temp.trial_report_repos) THEN 'trial'
            ELSE 'other'
        END AS cohort,
        COUNT(*) AS rounds
    FROM pre_merge_heads
    GROUP BY repo, pull_request
    HAVING MAX(in_window) = 1
)
SELECT
    cohort,
    COUNT(*) AS prs_reviewed,
    SUM(rounds) AS total_rounds,
    ROUND(AVG(rounds), 2) AS avg_rounds_per_pr,
    MAX(rounds) AS max_rounds_per_pr,
    SUM(CASE WHEN rounds >= 2 THEN 1 ELSE 0 END) AS prs_with_later_rounds
FROM pr_rounds
GROUP BY cohort
ORDER BY cohort DESC;

-- 2. Approval rate per routing round bucket and executed model (trial vs other)
-- Uses the persisted review_routing_round (recorded at dispatch/enqueue time)
-- and executed_model (recorded at successful delivery). Pre-trial rows without
-- those fields land in 'unknown' rather than being reconstructed from history
-- or attributed to an enqueue-time snapshot.
WITH pre_merge_verdicts AS (
    SELECT
        CASE
            WHEN lower(j.repo) IN (SELECT repo FROM temp.trial_report_repos) THEN 'trial'
            ELSE 'other'
        END AS cohort,
        CASE
            WHEN typeof(json_extract(j.payload, '$.review_routing_round')) = 'integer'
                 AND json_extract(j.payload, '$.review_routing_round') = 1 THEN '1'
            WHEN typeof(json_extract(j.payload, '$.review_routing_round')) = 'integer'
                 AND json_extract(j.payload, '$.review_routing_round') >= 2 THEN '2+'
            ELSE 'unknown'
        END AS round_bucket,
        COALESCE(NULLIF(trim(json_extract(j.payload, '$.executed_model')), ''), 'unknown') AS executed_model,
        trim(json_extract(j.payload, '$.result.decision')) AS decision
    FROM jobs j, temp.trial_report_params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.id IN (SELECT job_id FROM temp.trial_report_settled_reviews)
      AND j.pull_request > 0
      AND j.created_at >= p.since_utc
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 0
      AND trim(COALESCE(json_extract(j.payload, '$.result.decision'), '')) IN ('approved', 'changes_requested')
      AND trim(COALESCE(json_extract(j.payload, '$.head_sha'), '')) != ''
)
SELECT
    cohort,
    round_bucket,
    executed_model,
    COUNT(*) AS reviews,
    SUM(CASE WHEN decision = 'approved' THEN 1 ELSE 0 END) AS approved,
    ROUND(100.0 * SUM(CASE WHEN decision = 'approved' THEN 1 ELSE 0 END) / COUNT(*), 1) AS approval_rate_pct
FROM pre_merge_verdicts
GROUP BY cohort, round_bucket, executed_model
ORDER BY cohort DESC, round_bucket ASC, reviews DESC;

-- 3. Post-merge review open P0/P1 findings (trial vs other)
-- Scoped to the same eligible PR cohort measured by the pre-merge report.
-- Folds ledger observations recorded before until_utc per finding_uid (latest
-- non-QUOTED row in rowid insertion order, matching
-- workflow.LatestObservationsInOrder) BEFORE filtering for open P0/P1 so an
-- in-window executed/static answer clears an earlier open observation while an
-- answer recorded after until_utc cannot rewrite a closed trial window.
WITH eligible_prs AS (
    SELECT DISTINCT
        lower(j.repo) AS repo,
        j.pull_request
    FROM jobs j, temp.trial_report_params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.id IN (SELECT job_id FROM temp.trial_report_settled_reviews)
      AND j.pull_request > 0
      AND j.created_at >= p.since_utc
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 0
      AND trim(COALESCE(json_extract(j.payload, '$.result.decision'), '')) IN ('approved', 'changes_requested')
      AND trim(COALESCE(json_extract(j.payload, '$.head_sha'), '')) != ''
),
post_merge_reviews AS (
    SELECT
        j.id AS job_id,
        lower(j.repo) AS repo,
        j.pull_request,
        CASE
            WHEN lower(j.repo) IN (SELECT repo FROM temp.trial_report_repos) THEN 'trial'
            ELSE 'other'
        END AS cohort
    FROM jobs j
    JOIN temp.trial_report_params p ON 1 = 1
    JOIN eligible_prs ep
      ON ep.repo = lower(j.repo)
     AND ep.pull_request = j.pull_request
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.id IN (SELECT job_id FROM temp.trial_report_settled_reviews)
      AND j.pull_request > 0
      AND j.created_at >= p.since_utc
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 1
),
post_merge_prs AS (
    SELECT DISTINCT cohort, repo, pull_request
    FROM post_merge_reviews
),
post_merge_finding_uids AS (
    -- Only observations before the cutoff seed a finding: a later answer must
    -- not pull an older finding into a closed trial's fold.
    SELECT DISTINCT
        pm.repo,
        pm.pull_request,
        rfo.finding_uid
    FROM post_merge_reviews pm
    JOIN temp.trial_report_params p ON 1 = 1
    JOIN review_finding_observations rfo
      ON rfo.observer_job = pm.job_id
     AND julianday(rfo.observed_at) < julianday(p.until_utc)
),
folded_findings AS (
    SELECT
        u.repo,
        u.pull_request,
        u.finding_uid,
        rfo.state,
        upper(rfo.severity) AS severity,
        ROW_NUMBER() OVER (
            PARTITION BY u.repo, u.pull_request, u.finding_uid
            ORDER BY CASE WHEN rfo.evidence_kind != 'QUOTED' THEN 1 ELSE 0 END DESC, rfo.rowid DESC
        ) AS rn
    FROM post_merge_finding_uids u
    JOIN temp.trial_report_params p ON 1 = 1
    JOIN review_finding_observations rfo
      ON lower(rfo.repo) = u.repo
     AND rfo.pull_request = u.pull_request
     AND rfo.finding_uid = u.finding_uid
     AND julianday(rfo.observed_at) < julianday(p.until_utc)
),
open_post_merge_p0_p1 AS (
    SELECT
        repo,
        pull_request,
        finding_uid,
        severity
    FROM folded_findings
    WHERE rn = 1
      AND state = 'open'
      AND severity IN ('P0', 'P1')
),
post_merge_p0_p1 AS (
    SELECT
        pr.cohort,
        pr.repo,
        pr.pull_request,
        COUNT(DISTINCT CASE WHEN f.severity = 'P0' THEN f.finding_uid END) AS p0_count,
        COUNT(DISTINCT CASE WHEN f.severity = 'P1' THEN f.finding_uid END) AS p1_count
    FROM post_merge_prs pr
    LEFT JOIN open_post_merge_p0_p1 f
      ON f.repo = pr.repo
     AND f.pull_request = pr.pull_request
    GROUP BY pr.cohort, pr.repo, pr.pull_request
)
SELECT
    cohort,
    COUNT(*) AS post_merge_prs,
    SUM(p0_count) AS post_merge_p0,
    SUM(p1_count) AS post_merge_p1,
    SUM(CASE WHEN p0_count + p1_count > 0 THEN 1 ELSE 0 END) AS prs_with_p0_or_p1,
    ROUND(100.0 * SUM(CASE WHEN p0_count + p1_count > 0 THEN 1 ELSE 0 END) / COUNT(*), 1) AS p0_p1_pr_rate_pct
FROM post_merge_p0_p1
GROUP BY cohort
ORDER BY cohort DESC;
