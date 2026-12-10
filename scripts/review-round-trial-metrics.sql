-- Read-only metrics report for the #3089 7-day later-rounds review model trial.
--
-- Compares the trial cohort (jerryfane/energy-finance-map, themartianapp/tandem,
-- jerryfane/anysandbox) against all other repositories for:
--   1. Rounds per PR
--   2. Per-round approval rate (round 1 vs rounds 2+, with executed model)
--   3. Post-merge review open P0/P1 findings on those PRs
--
-- Usage (read-only against the live DB):
--   sqlite3 -header -column -readonly ~/.gitmoot/gitmoot.db < scripts/review-round-trial-metrics.sql
--
-- Adjust the date window in the `params` CTE below to match the trial dates.

-- 1. Rounds per PR (trial vs other)
-- Number heads over the full PR history up to until_utc, then keep PRs that
-- had at least one pre-merge verdict inside [since_utc, until_utc).
WITH params AS (
    SELECT
        '2026-12-10 00:00:00' AS since_utc,
        '2026-12-18 00:00:00' AS until_utc
),
pre_merge_heads AS (
    SELECT
        lower(j.repo) AS repo,
        j.pull_request,
        lower(trim(json_extract(j.payload, '$.head_sha'))) AS head_sha,
        MIN(j.created_at) AS first_seen_at,
        MAX(CASE WHEN j.created_at >= p.since_utc THEN 1 ELSE 0 END) AS in_window
    FROM jobs j, params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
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
            WHEN repo IN ('jerryfane/energy-finance-map', 'themartianapp/tandem', 'jerryfane/anysandbox') THEN 'trial'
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

-- 2. Approval rate per round bucket and executed model (trial vs other)
-- Number rounds over the full PR history up to until_utc before applying the
-- reporting window, so a round-2 verdict whose round 1 predates since_utc stays
-- in bucket 2+.
WITH params AS (
    SELECT
        '2026-12-10 00:00:00' AS since_utc,
        '2026-12-18 00:00:00' AS until_utc
),
pre_merge_verdicts AS (
    SELECT
        j.id,
        lower(j.repo) AS repo,
        j.pull_request,
        lower(trim(json_extract(j.payload, '$.head_sha'))) AS head_sha,
        j.created_at,
        trim(json_extract(j.payload, '$.result.decision')) AS decision,
        COALESCE(NULLIF(trim(json_extract(j.payload, '$.model')), ''), j.model) AS executed_model
    FROM jobs j, params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.pull_request > 0
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 0
      AND trim(COALESCE(json_extract(j.payload, '$.result.decision'), '')) IN ('approved', 'changes_requested')
      AND trim(COALESCE(json_extract(j.payload, '$.head_sha'), '')) != ''
),
head_order AS (
    SELECT
        repo,
        pull_request,
        head_sha,
        ROW_NUMBER() OVER (PARTITION BY repo, pull_request ORDER BY MIN(created_at), head_sha) AS round_num
    FROM pre_merge_verdicts
    GROUP BY repo, pull_request, head_sha
)
SELECT
    CASE
        WHEN v.repo IN ('jerryfane/energy-finance-map', 'themartianapp/tandem', 'jerryfane/anysandbox') THEN 'trial'
        ELSE 'other'
    END AS cohort,
    CASE WHEN h.round_num = 1 THEN '1' ELSE '2+' END AS round_bucket,
    v.executed_model,
    COUNT(*) AS reviews,
    SUM(CASE WHEN v.decision = 'approved' THEN 1 ELSE 0 END) AS approved,
    ROUND(100.0 * SUM(CASE WHEN v.decision = 'approved' THEN 1 ELSE 0 END) / COUNT(*), 1) AS approval_rate_pct
FROM pre_merge_verdicts v
JOIN params p ON 1 = 1
JOIN head_order h
  ON h.repo = v.repo
 AND h.pull_request = v.pull_request
 AND h.head_sha = v.head_sha
WHERE v.created_at >= p.since_utc
  AND v.created_at < p.until_utc
GROUP BY cohort, round_bucket, v.executed_model
ORDER BY cohort DESC, round_bucket ASC, reviews DESC;

-- 3. Post-merge review open P0/P1 findings (trial vs other)
-- Scoped to the same eligible PR cohort measured by the pre-merge report.
WITH params AS (
    SELECT
        '2026-12-10 00:00:00' AS since_utc,
        '2026-12-18 00:00:00' AS until_utc
),
eligible_prs AS (
    SELECT DISTINCT
        lower(j.repo) AS repo,
        j.pull_request
    FROM jobs j, params p
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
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
            WHEN lower(j.repo) IN ('jerryfane/energy-finance-map', 'themartianapp/tandem', 'jerryfane/anysandbox') THEN 'trial'
            ELSE 'other'
        END AS cohort
    FROM jobs j
    JOIN params p ON 1 = 1
    JOIN eligible_prs ep
      ON ep.repo = lower(j.repo)
     AND ep.pull_request = j.pull_request
    WHERE j.type = 'review'
      AND j.state = 'succeeded'
      AND j.pull_request > 0
      AND j.created_at >= p.since_utc
      AND j.created_at < p.until_utc
      AND json_valid(j.payload)
      AND COALESCE(json_extract(j.payload, '$.post_merge_review'), 0) = 1
),
post_merge_p0_p1 AS (
    SELECT
        pm.cohort,
        pm.repo,
        pm.pull_request,
        COUNT(DISTINCT CASE WHEN upper(rfo.severity) = 'P0' THEN rfo.finding_uid END) AS p0_count,
        COUNT(DISTINCT CASE WHEN upper(rfo.severity) = 'P1' THEN rfo.finding_uid END) AS p1_count
    FROM post_merge_reviews pm
    LEFT JOIN review_finding_observations rfo
      ON rfo.observer_job = pm.job_id
     AND rfo.state = 'open'
     AND upper(rfo.severity) IN ('P0', 'P1')
    GROUP BY pm.cohort, pm.repo, pm.pull_request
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
