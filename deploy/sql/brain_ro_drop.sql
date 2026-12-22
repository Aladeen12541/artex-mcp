-- Removes what brain_ro.sql created: the schema brain_ro with its views and
-- the role artex_brain_ro. Stop artex-mcp first; ARTEX's own tables are not
-- touched. Idempotent.

BEGIN;

DROP SCHEMA IF EXISTS brain_ro CASCADE;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'artex_brain_ro') THEN
        EXECUTE format('REVOKE ALL ON DATABASE %I FROM artex_brain_ro', current_database());
        -- Only a role with the privileges of artex_brain_ro (a superuser)
        -- may run DROP OWNED; the role owns nothing brain_ro.sql created.
        IF pg_catalog.pg_has_role('artex_brain_ro', 'USAGE') THEN
            DROP OWNED BY artex_brain_ro;
        END IF;
        DROP ROLE artex_brain_ro;
    END IF;
END
$$;

COMMIT;
