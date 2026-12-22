-- The design record's variants of the running example, for the scenarios
-- shop's own schema cannot hold: a soft-delete column on posts (§21.3).
ALTER TABLE app.posts ADD deleted_at timestamptz;

-- A table of citext values, which the citext type plugin declares
-- case-insensitive (§8.3): a column, an array of it and a domain over it.
-- citext lives in a schema off the search path, so its operators compare
-- as citext only when named by their schema. Its version is pinned, as
-- servers from Postgres 18 on install a newer one, which the catalog's
-- fingerprint, and so the generated code, would hold.
CREATE SCHEMA ext;
CREATE EXTENSION citext SCHEMA ext VERSION '1.6';
CREATE DOMAIN app.handle AS ext.citext;
-- Its key is citext, so merging by it is Fallible (§8.9).
CREATE TABLE app.members (
  nick    ext.citext PRIMARY KEY,
  aliases ext.citext[],
  handle  app.handle
);
