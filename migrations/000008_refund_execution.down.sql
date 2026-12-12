ALTER TABLE refunds
    DROP INDEX idx_refunds_status_due,
    DROP COLUMN next_attempt_at,
    DROP COLUMN attempts;
