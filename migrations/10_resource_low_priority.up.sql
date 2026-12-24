-- The runner sends the file as one query, so SET LOCAL holds for the ALTER.
-- Without it an ALTER waiting for a long reader queues every claim, heartbeat
-- and request behind itself; now it gives up and the next start tries again.
-- IF NOT EXISTS: a start killed after the ALTER leaves the version at 9.
SET LOCAL lock_timeout = '3s';
ALTER TABLE resource ADD COLUMN IF NOT EXISTS low_priority boolean NOT NULL DEFAULT false;
