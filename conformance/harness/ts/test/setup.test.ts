// Setting up what scenarios run on, and running them from the command line.

import { afterEach, expect, test } from "bun:test";
import { mkdtemp, readFile, readdir, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import * as mysql from "../src/mysql.ts";
import { database, replicaOf } from "../src/postgres.ts";
import type { Scenario } from "../src/harness.ts";
import { missing, open, scenarios, skipped } from "../src/scenarios.ts";
import { root, rotationWait, schemas } from "../src/schemas.ts";
import * as sqlite from "../src/sqlite.ts";
import * as sqlserver from "../src/sqlserver.ts";

const base = process.env["DQL_TEST_POSTGRES_URL"] ?? "";
const mysqlBase = process.env["DQL_TEST_MYSQL_URL"] ?? "";
const mysqlReplica = process.env["DQL_TEST_MYSQL_REPLICA_URL"] ?? "";
const mariadbBase = process.env["DQL_TEST_MARIADB_URL"] ?? "";
const mariadbReplica = process.env["DQL_TEST_MARIADB_REPLICA_URL"] ?? "";
const sqlserverBase = process.env["DQL_TEST_SQLSERVER_URL"] ?? "";
const sqlserverReplica = process.env["DQL_TEST_SQLSERVER_REPLICA_URL"] ?? "";
const saved = { ...process.env };

afterEach(() => {
  process.env["DQL_TEST_POSTGRES_URL"] = saved["DQL_TEST_POSTGRES_URL"] as string;
  process.env["DQL_TEST_POSTGRES_REPLICA_URL"] = saved["DQL_TEST_POSTGRES_REPLICA_URL"] as string;
  process.env["DQL_TEST_MYSQL_URL"] = saved["DQL_TEST_MYSQL_URL"] as string;
  delete process.env["DQL_CONFORMANCE_OUTCOMES"];
});

test("a database whose DDL fails is dropped", async () => {
  const ddl = join(await mkdtemp(join(tmpdir(), "ddl-")), "bad.sql");
  await writeFile(ddl, "NOT SQL");
  await expect(database(base, [ddl])).rejects.toThrow("syntax error");
});

test("a server that is no replica", async () => {
  const shop = (await schemas())["shop"];
  const { dsn, drop } = await database(
    base,
    (shop?.ddl ?? []).map((f) => join(root, f)),
  );
  try {
    await expect(replicaOf(dsn, base, 100)).rejects.toThrow("the replica has not replayed");
    // A replica that cannot be reached fails with the error it gave.
    const down = new URL(base);
    down.port = "1";
    down.hostname = "localhost";
    await expect(replicaOf(dsn, down.toString(), 100)).rejects.toThrow(/has not replayed \S+: \w*Error/);
    rotationWait.ms = 100;
    await expect(shop?.open(dsn, [dsn], 0, "prepare", {}) as Promise<unknown>).rejects.toThrow("the replica did not enter rotation");
  } finally {
    rotationWait.ms = 10_000;
    await drop();
  }
});

test("open", async () => {
  await expect(open("nope", "prepare", false, 0)).rejects.toThrow("no schema nope");
  // The driver has no simple mode, so the executor does not open.
  await expect(open("shop", "simple", false, 0)).rejects.toThrow("statement mode");
  process.env["DQL_TEST_POSTGRES_REPLICA_URL"] = "";
  await expect(open("shop", "prepare", true, 0)).rejects.toThrow("DQL_TEST_POSTGRES_REPLICA_URL is not set");
  process.env["DQL_TEST_POSTGRES_URL"] = "";
  await expect(open("shop", "prepare", false, 0)).rejects.toThrow("DQL_TEST_POSTGRES_URL is not set");
  process.env["DQL_TEST_MYSQL_URL"] = "";
  await expect(open("shop", "prepare", false, 0, "mysql")).rejects.toThrow("DQL_TEST_MYSQL_URL is not set");
  await expect(open("shop", "prepare", false, 0, "nope")).rejects.toThrow("no dialect nope");
  expect(() => missing({ scenario: "s", schema: "shop", steps: [] } as never, "nope")).toThrow("no dialect nope");
});

test("MySQL", async () => {
  expect(mysql.url("u:p@w@tcp(db:3307)/x")).toBe("mysql://u:p%40w@db:3307/x");
  expect(mysql.url("u@/x?parseTime=true")).toBe("mysql://u@127.0.0.1:3306/x");
  expect(mysql.url("/")).toBe("mysql://127.0.0.1:3306/");
  expect(() => mysql.url("nonsense")).toThrow("nonsense is not a MySQL DSN");
  await expect(mysql.inject("/", { delay: "soon" })).rejects.toThrow("delay: ");
  await expect(mysql.inject("/", { class: "SerializationFailure", times: 1 })).rejects.toThrow("no injected failure of class SerializationFailure");
  // A database whose DDL fails is dropped.
  const ddl = join(await mkdtemp(join(tmpdir(), "ddl-")), "bad.sql");
  await writeFile(ddl, "NOT SQL");
  await expect(mysql.database(mysqlBase, [ddl])).rejects.toThrow("SQL syntax");
  // A replica that has not applied the primary's writes in time fails.
  const table = join(await mkdtemp(join(tmpdir(), "ddl-")), "t.sql");
  await writeFile(table, "CREATE TABLE t (id INT PRIMARY KEY)");
  await mysql.replay(mysqlReplica, true);
  const { dsn, drop } = await mysql.database(mysqlBase, [table]);
  try {
    await expect(mysql.replicaOf(dsn, mysqlReplica, 0.1)).rejects.toThrow("the replica has not applied");
  } finally {
    await mysql.replay(mysqlReplica, false);
    await drop();
  }
  // The same holds for MariaDB's replica, by MariaDB's GTIDs.
  await mysql.replay(mariadbReplica, true);
  const maria = await mysql.mariadbDatabase(mariadbBase, [table]);
  try {
    await expect(mysql.mariadbReplicaOf(maria.dsn, mariadbReplica, 0.1)).rejects.toThrow("the replica has not replayed");
  } finally {
    await mysql.replay(mariadbReplica, false);
    await maria.drop();
  }
});

test("SQLite", async () => {
  // A database whose DDL fails is removed.
  const ddl = join(await mkdtemp(join(tmpdir(), "ddl-")), "bad.sql");
  await writeFile(ddl, "NOT SQL");
  await expect(sqlite.database("", [ddl])).rejects.toThrow("syntax error");
  // With no server, nothing injects failures, ends connections or replicates.
  const shop = (await schemas("sqlite"))["shop"];
  for (const p of [shop?.inject("", {}), shop?.terminate(""), shop?.replay("", true)]) {
    await expect(p as Promise<void>).rejects.toThrow("SQLite runs in the process");
  }
  await expect(open("shop", "prepare", true, 0, "sqlite")).rejects.toThrow("SQLite has no replica");
});

test("SQL Server", async () => {
  await expect(sqlserver.inject(sqlserverBase, { delay: "soon", times: 1 })).rejects.toThrow("delay: ");
  await expect(sqlserver.inject(sqlserverBase, { class: "SerializationFailure", times: 1 })).rejects.toThrow("no injected failure of class SerializationFailure on SQL Server");
  // A plan of no times, or of a stall, needs no session of the harness's.
  expect([sqlserver.helper("deadlock", 0), sqlserver.helper("lock_timeout", 0), sqlserver.helper("stall", 1)]).toEqual(["", "", ""]);
  // A database whose DDL fails is dropped.
  const ddl = join(await mkdtemp(join(tmpdir(), "ddl-")), "bad.sql");
  await writeFile(ddl, "NOT SQL");
  await expect(sqlserver.database(sqlserverBase, [ddl])).rejects.toThrow("Incorrect syntax");
  // A server that refuses the login fails to connect.
  await expect(sqlserver.run("sqlserver://nobody:wrong@127.0.0.1:1433", "SELECT 1")).rejects.toThrow("Login failed");
  const { dsn, drop } = await sqlserver.database(sqlserverBase, []);
  try {
    // A secondary that does not serve a database in time fails; it is
    // added to the group once.
    await expect(sqlserver.replicaOf(dsn, sqlserverReplica, 0)).rejects.toThrow("the secondary does not serve");
    // The availability group's listener, the primary's address, routes a
    // connection with read-only intent to a database of the group to the
    // secondary, through tedious as through go-mssqldb.
    const replica = await sqlserver.replicaOf(dsn, sqlserverReplica);
    const listener = new URL(dsn);
    listener.searchParams.set("ApplicationIntent", "ReadOnly");
    const name = async (d: string) => (await sqlserver.query(d, "SELECT @@SERVERNAME AS n"))[0]?.["n"];
    expect(await name(listener.toString())).toBe(await name(replica));
  } finally {
    await drop();
  }
  // Seeding the secondary can take tens of seconds.
}, 120_000);

test("scenarios", async () => {
  const out = await mkdtemp(join(tmpdir(), "outcomes-"));
  process.env["DQL_CONFORMANCE_OUTCOMES"] = out;
  const lines: string[] = [];
  expect(await scenarios(["raw"], (l) => lines.push(l))).toBe(0);
  expect(lines).toEqual(["ok prepare/raw", "ok describe/raw", "ok mysql/prepare/raw", "ok mysql/simple/raw", "ok mariadb/prepare/raw", "ok mariadb/simple/raw", "ok sqlite/prepare/raw", "ok sqlserver/prepare/raw"]);
  expect((await readdir(out)).sort()).toEqual(["describe", "mariadb", "mysql", "prepare", "sqlite", "sqlserver"]);
  expect((await readdir(join(out, "mysql"))).sort()).toEqual(["prepare", "simple"]);
  expect(JSON.parse(await readFile(join(out, "prepare", "raw.json"), "utf8"))[0].op).toBe("tenants.insert");
  expect(JSON.parse(await readFile(join(out, "mysql", "simple", "raw.json"), "utf8"))[0].op).toBe("tenants.insert");
  expect(JSON.parse(await readFile(join(out, "sqlite", "prepare", "raw.json"), "utf8"))[0].op).toBe("tenants.insert");
  expect(JSON.parse(await readFile(join(out, "sqlserver", "prepare", "raw.json"), "utf8"))[0].op).toBe("tenants.insert");
});

test("scenarios with problems", async () => {
  const dir = await mkdtemp(join(tmpdir(), "scenarios-"));
  await writeFile(join(dir, "s.yaml"), "scenario: s\nschema: shop\nsteps:\n  - op: tenants.count\n    expect: { value: 1 }\n");
  const lines: string[] = [];
  expect(await scenarios([], (l) => lines.push(l), dir)).toBe(8);
  expect(lines).toEqual(
    ["prepare", "describe", "mysql/prepare", "mysql/simple", "mariadb/prepare", "mariadb/simple", "sqlite/prepare", "sqlserver/prepare"].flatMap((m) => [`${m}/s step 1 (tenants.count): want value 1, got 0`, `FAIL ${m}/s`]),
  );
});

test("a scenario needing a feature a dialect lacks is skipped there", async () => {
  const lines: string[] = [];
  expect(await scenarios(["tinyint-bool"], (l) => lines.push(l))).toBe(0);
  expect(lines).toEqual([
    "skip prepare/tinyint-bool: Postgres lacks tinyint-bool",
    "skip describe/tinyint-bool: Postgres lacks tinyint-bool",
    "ok mysql/prepare/tinyint-bool",
    "ok mysql/simple/tinyint-bool",
    "ok mariadb/prepare/tinyint-bool",
    "ok mariadb/simple/tinyint-bool",
    "skip sqlite/prepare/tinyint-bool: SQLite lacks tinyint-bool",
    "skip sqlserver/prepare/tinyint-bool: SQL Server lacks tinyint-bool",
  ]);
});

test("a shop_variants scenario runs on every dialect", async () => {
  const dir = await mkdtemp(join(tmpdir(), "scenarios-"));
  await writeFile(join(dir, "v.yaml"), "scenario: v\nschema: shop_variants\nsteps:\n  - op: tenants.count\n    expect: { value: 0 }\n");
  const lines: string[] = [];
  expect(await scenarios([], (l) => lines.push(l), dir)).toBe(0);
  expect(lines).toEqual([
    "ok prepare/v",
    "ok describe/v",
    "ok mysql/prepare/v",
    "ok mysql/simple/v",
    "ok mariadb/prepare/v",
    "ok mariadb/simple/v",
    "ok sqlite/prepare/v",
    "ok sqlserver/prepare/v",
  ]);
});

test("a scenario on a schema a dialect lacks is skipped there", async () => {
  const sc: Scenario = { scenario: "n", schema: "nowhere", steps: [] };
  expect(await skipped(sc, "sqlite")).toBe("SQLite has no schema nowhere");
});
