#!/usr/bin/env bash
# Starts the secondary's SQL Server, then makes it and the primary a
# read-scale availability group, dql (compose.yaml). Each step is skipped
# when done, so a restart repeats none of them.
set -euo pipefail
/opt/mssql/bin/sqlservr &
server=$!

run() {
  /opt/mssql-tools18/bin/sqlcmd -C -S "$1" -U sa -P "$MSSQL_SA_PASSWORD" -b -h -1 -W -Q "SET NOCOUNT ON; $2"
}
for host in sqlserver sqlserver-secondary; do
  until run "$host" "SELECT 1" >/dev/null 2>&1; do sleep 1; done
done

# The endpoints authenticate with one certificate, made on the primary and
# copied to the secondary as hex, which sqlcmd prints in 200-character lines
# because it cuts long values.
for host in sqlserver sqlserver-secondary; do
  run "$host" "IF NOT EXISTS (SELECT 1 FROM sys.symmetric_keys WHERE name = '##MS_DatabaseMasterKey##')
CREATE MASTER KEY ENCRYPTION BY PASSWORD = 'Dql-Master-2026!'"
done
run sqlserver "IF CERT_ID('dql_ag') IS NULL CREATE CERTIFICATE dql_ag WITH SUBJECT = 'dql availability group', EXPIRY_DATE = '2099-01-01'"
hex() {
  run sqlserver "DECLARE @x varchar(8000) = CONVERT(varchar(8000), $1, 1);
SELECT SUBSTRING(@x, n * 200 + 1, 200) FROM (SELECT TOP (40) ROW_NUMBER() OVER (ORDER BY object_id) - 1 AS n FROM sys.all_objects) t
WHERE n * 200 < LEN(@x) ORDER BY n" | tr -d '\n\r '
}
cert=$(hex "CERTENCODED(CERT_ID('dql_ag'))")
key=$(hex "CERTPRIVATEKEY(CERT_ID('dql_ag'), 'Dql-Key-2026!')")
run sqlserver-secondary "IF CERT_ID('dql_ag') IS NULL
CREATE CERTIFICATE dql_ag FROM BINARY = $cert WITH PRIVATE KEY (BINARY = $key, DECRYPTION BY PASSWORD = 'Dql-Key-2026!')"
for host in sqlserver sqlserver-secondary; do
  run "$host" "IF NOT EXISTS (SELECT 1 FROM sys.database_mirroring_endpoints)
CREATE ENDPOINT dql_hadr STATE = STARTED AS TCP (LISTENER_PORT = 5022)
FOR DATABASE_MIRRORING (ROLE = ALL, AUTHENTICATION = CERTIFICATE dql_ag, ENCRYPTION = REQUIRED ALGORITHM AES)"
done

# Each replica's read-only routing URL is where a client on the host
# reaches it: compose publishes the secondary's port 1433 as 14331.
run sqlserver "IF NOT EXISTS (SELECT 1 FROM sys.availability_groups) BEGIN
CREATE AVAILABILITY GROUP dql WITH (CLUSTER_TYPE = NONE) FOR REPLICA ON
  N'sqlserver' WITH (ENDPOINT_URL = N'tcp://sqlserver:5022', AVAILABILITY_MODE = ASYNCHRONOUS_COMMIT,
    FAILOVER_MODE = MANUAL, SEEDING_MODE = AUTOMATIC,
    PRIMARY_ROLE (ALLOW_CONNECTIONS = ALL, READ_ONLY_ROUTING_LIST = (N'sqlserver-secondary')),
    SECONDARY_ROLE (ALLOW_CONNECTIONS = ALL, READ_ONLY_ROUTING_URL = N'TCP://localhost:1433')),
  N'sqlserver-secondary' WITH (ENDPOINT_URL = N'tcp://sqlserver-secondary:5022', AVAILABILITY_MODE = ASYNCHRONOUS_COMMIT,
    FAILOVER_MODE = MANUAL, SEEDING_MODE = AUTOMATIC,
    PRIMARY_ROLE (ALLOW_CONNECTIONS = ALL),
    SECONDARY_ROLE (ALLOW_CONNECTIONS = ALL, READ_ONLY_ROUTING_URL = N'TCP://localhost:14331'));
ALTER AVAILABILITY GROUP dql GRANT CREATE ANY DATABASE;
END"
run sqlserver-secondary "IF NOT EXISTS (SELECT 1 FROM sys.availability_groups) BEGIN
ALTER AVAILABILITY GROUP dql JOIN WITH (CLUSTER_TYPE = NONE);
ALTER AVAILABILITY GROUP dql GRANT CREATE ANY DATABASE;
END"
# Without a cluster manager, the listener is the primary's own address.
run sqlserver "IF NOT EXISTS (SELECT 1 FROM sys.availability_group_listeners)
ALTER AVAILABILITY GROUP dql ADD LISTENER N'dql-listener' (WITH IP ((N'10.231.7.10', N'255.255.255.0')), PORT = 1433)"
wait $server
