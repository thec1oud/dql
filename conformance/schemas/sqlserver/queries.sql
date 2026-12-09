-- The running example's query file on SQL Server: the queries of design
-- record §17.3, a list and a write. Each parameter becomes @p1, @p2 and on,
-- numbered by the query's parameters, so the same parameter can appear
-- twice. SQL Server finds an unqualified name in the login's default
-- schema, so each table is named with its schema.

-- name: GetUserByEmail :one
-- returns: user.full
SELECT id, tenant_id, email, display_name, created_at, updated_at, version
FROM app.users
WHERE tenant_id = @scope.tenant_id AND email = @email;

-- name: AuthorPostCounts :many
-- consistency: any
SELECT u.id AS author_id, u.display_name, count(p.id) AS posts
FROM app.users u
LEFT JOIN app.posts p ON p.author_id = u.id
WHERE u.tenant_id = @scope.tenant_id
GROUP BY u.id, u.display_name;

-- name: UsersByEmail :many
SELECT id, email
FROM app.users
WHERE tenant_id = @scope.tenant_id AND email IN (sqlc.slice(emails))
ORDER BY id;

-- name: SearchUsers :many
SELECT TOP (@lim) id, display_name
FROM app.users
WHERE tenant_id = @scope.tenant_id AND (@name = N'' OR display_name LIKE N'%' + @name + N'%')
ORDER BY id;

-- name: RenameUser :execrows
UPDATE app.users
SET display_name = sqlc.narg(display_name), version = version + 1
WHERE tenant_id = @scope.tenant_id AND id = @id AND version = @version;

-- name: LatestPosts :many
-- APPLY is SQL Server's lateral join: OUTER APPLY keeps an author with
-- no posts, with a NULL title, and CROSS APPLY's count always has a row.
SELECT u.id AS author_id, u.email, x.title AS latest_title, c.posts
FROM app.users u
OUTER APPLY (SELECT TOP 1 p.title FROM app.posts p WHERE p.author_id = u.id ORDER BY p.id DESC) x
CROSS APPLY (SELECT count(*) AS posts FROM app.posts p WHERE p.author_id = u.id) c
WHERE u.tenant_id = @scope.tenant_id
ORDER BY u.id;

-- name: UpsertTag :one
-- A MERGE's OUTPUT says what each row's clause did; inserted is never
-- NULL here, since no clause deletes.
MERGE app.tags WITH (HOLDLOCK) AS t
USING (VALUES (@name)) AS s (name)
ON t.name = s.name
WHEN MATCHED THEN UPDATE SET name = s.name
WHEN NOT MATCHED THEN INSERT (name) VALUES (s.name)
OUTPUT $action AS action, inserted.id, inserted.name;

-- name: SetPostTags :many
-- Makes a post's tags exactly the listed ones: inserted is NULL for a
-- removed tag, deleted for an added one.
MERGE app.post_tags WITH (HOLDLOCK) AS t
USING (SELECT @post AS post_id, id AS tag_id FROM app.tags WHERE id IN (sqlc.slice(tags))) AS s
ON t.post_id = s.post_id AND t.tag_id = s.tag_id
WHEN NOT MATCHED THEN INSERT (post_id, tag_id) VALUES (s.post_id, s.tag_id)
WHEN NOT MATCHED BY SOURCE AND t.post_id = @post THEN DELETE
OUTPUT $action AS action, inserted.tag_id AS added, deleted.tag_id AS removed;

-- name: BumpVersions :execrows
-- :execrows counts the rows the MERGE's clauses changed.
MERGE app.users AS t
USING (SELECT id FROM app.users WHERE tenant_id = @scope.tenant_id AND email IN (sqlc.slice(emails))) AS s
ON t.id = s.id
WHEN MATCHED THEN UPDATE SET version = t.version + 1;
