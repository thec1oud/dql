-- Makes this server a replica of the MariaDB service: it replays the
-- primary's binary log from the start, by MariaDB's GTIDs. The primary's
-- image initializes it without logging, so the log holds only what the
-- tests write.
CHANGE MASTER TO
  MASTER_HOST = 'mariadb', MASTER_USER = 'root', MASTER_PASSWORD = 'root',
  MASTER_USE_GTID = slave_pos, MASTER_CONNECT_RETRY = 1;
START REPLICA;
