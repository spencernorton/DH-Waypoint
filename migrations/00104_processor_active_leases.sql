-- +goose Up
CREATE TABLE processor_active_leases (
 job_id text PRIMARY KEY REFERENCES processor_jobs(job_id) ON DELETE CASCADE ON UPDATE CASCADE,
 lease_until timestamptz NOT NULL
);
CREATE INDEX processor_active_leases_deadline ON processor_active_leases(lease_until);

-- Preserve old writers during an upgrade. An active row becomes visible in
-- the same transaction as its job and rolls back with it.
-- +goose StatementBegin
CREATE FUNCTION processor_project_active_lease() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND NEW.lease_until IS NOT DISTINCT FROM OLD.lease_until THEN
  RETURN NEW;
 END IF;
 IF NEW.lease_until IS NOT NULL THEN
  INSERT INTO processor_active_leases(job_id,lease_until) VALUES(NEW.job_id,NEW.lease_until)
  ON CONFLICT(job_id) DO UPDATE SET lease_until=EXCLUDED.lease_until;
 ELSIF TG_OP='UPDATE' THEN
  DELETE FROM processor_active_leases WHERE job_id=NEW.job_id;
 END IF;
 RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER processor_project_active_lease AFTER INSERT OR UPDATE OF lease_until ON processor_jobs
 FOR EACH ROW EXECUTE FUNCTION processor_project_active_lease();

INSERT INTO processor_active_leases(job_id,lease_until)
 SELECT job_id,lease_until FROM processor_jobs WHERE lease_until IS NOT NULL
 ON CONFLICT (job_id) DO NOTHING;

-- +goose Down
DROP TRIGGER processor_project_active_lease ON processor_jobs;
DROP FUNCTION processor_project_active_lease();
DROP TABLE processor_active_leases;
