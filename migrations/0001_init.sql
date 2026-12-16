-- 0001_init: create the core schema.
--
-- ORBIT keeps one PostgreSQL database with one writer per schema (D-24).
-- The core schema belongs to the Core service: tenants, users, deliveries,
-- offers and obligations arrive in Phase 2.
CREATE SCHEMA IF NOT EXISTS core;

COMMENT ON SCHEMA core IS 'ORBIT domain data written by the Core service';
