DROP TABLE IF EXISTS bootstrap_state;
DROP TABLE IF EXISTS api_keys;
DROP TABLE IF EXISTS projects;
DROP TABLE IF EXISTS org_members;
DROP TABLE IF EXISTS orgs;
DROP TABLE IF EXISTS users;
-- citext is left installed; dropping extensions is destructive to unknown
-- dependent objects and never needed for append-only migration hygiene.
