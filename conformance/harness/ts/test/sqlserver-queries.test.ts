// The query files' MERGE and APPLY queries run on SQL Server, as
// conformance/harness/go's TestSQLServerQueries runs them in Go
// (conformance/schemas/sqlserver/queries.sql): OUTER APPLY keeps an author
// with no posts, a MERGE's OUTPUT says what each clause did, with inserted
// and deleted NULL where its clause leaves them so, and :execrows counts
// the rows a MERGE changed, only in the handle's scope. SQL Server refuses
// OUTPUT without INTO on a table with an enabled trigger, so the test
// disables the triggers inject.sql adds.

import { afterAll, beforeAll, expect, test } from "bun:test";
import { parseUuid } from "@dql/runtime";
import type * as shopdb from "../sqlservershopdb/index.dql.ts";
import { type Opened, open } from "../src/scenarios.ts";

let shop: Opened;

beforeAll(async () => {
  shop = await open("shop", "prepare", false, 0, "sqlserver");
  const t = shop.target;
  await t.schema.exec(t.dsn as string, "ALTER TABLE app.tags DISABLE TRIGGER ALL; ALTER TABLE app.post_tags DISABLE TRIGGER ALL; ALTER TABLE app.users DISABLE TRIGGER ALL");
});

afterAll(async () => {
  await shop.close();
});

test("MERGE and APPLY queries", async () => {
  const db = shop.target.db as shopdb.Db;
  const acme = await db.tenants.insert({ id: parseUuid(crypto.randomUUID()), name: "acme" });
  const h = db.withScope({ tenantId: acme.id });
  const ann = await h.users.insert({ email: "ann@acme.com", passwordHash: "x" });
  const bob = await h.users.insert({ email: "bob@acme.com", passwordHash: "x" });
  const first = await h.posts.insert({ authorId: ann.id, title: "One" });
  await h.posts.insert({ authorId: ann.id, title: "Two" });

  expect(await h.queries.latestPosts()).toEqual([
    { authorId: ann.id, email: "ann@acme.com", latestTitle: "Two", posts: 2 },
    { authorId: bob.id, email: "bob@acme.com", latestTitle: null, posts: 0 },
  ]);

  const added = await db.queries.upsertTag("ts");
  expect(added.action).toBe("INSERT");
  expect(await db.queries.upsertTag("ts")).toEqual({ action: "UPDATE", id: added.id, name: "ts" });
  const sql = await db.queries.upsertTag("sql");

  expect(await db.queries.setPostTags(first.id, [added.id])).toEqual([{ action: "INSERT", added: added.id, removed: null }]);
  const retagged = await h.queries.setPostTags(first.id, [sql.id]);
  retagged.sort((a, b) => a.action.localeCompare(b.action));
  expect(retagged).toEqual([
    { action: "DELETE", added: null, removed: added.id },
    { action: "INSERT", added: sql.id, removed: null },
  ]);

  expect(await h.queries.bumpVersions(["ANN@acme.com", "bob@acme.com", "nobody@acme.com"])).toBe(2);
  const other = db.withScope({ tenantId: parseUuid(crypto.randomUUID()) });
  expect(await other.queries.bumpVersions(["ann@acme.com"])).toBe(0);
  expect((await h.queries.getUserByEmail("ann@acme.com")).version).toBe(ann.version + 1);
});
