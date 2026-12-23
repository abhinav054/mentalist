-- Development only. Production supplies a secret-managed NOSUPERUSER NOBYPASSRLS role.
CREATE ROLE memory_app LOGIN PASSWORD 'local-development-only' NOSUPERUSER NOBYPASSRLS;
