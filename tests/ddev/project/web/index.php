<?php

require __DIR__ . '/sites/default/settings.php';
$connection = $databases['default']['default'];
['host' => $host, 'port' => $port, 'database' => $database, 'username' => $user, 'password' => $password, 'driver' => $driver] = $connection;

if ($driver === 'pgsql') {
    if ($host !== 'db' || (int) $port !== 5432) {
        throw new RuntimeException('Expected DDEV’s generated PostgreSQL settings');
    }
    $pg = pg_connect("host=$host port=$port dbname=$database user=$user password=$password");
    if (!$pg) {
        throw new RuntimeException('pg_connect failed');
    }
    $iso = pg_fetch_result(pg_query($pg, 'SHOW transaction_isolation'), 0, 0);
    if ($iso !== 'read committed') {
        throw new RuntimeException("Expected read committed isolation, got $iso");
    }
    $trgm = pg_fetch_result(pg_query($pg, "SELECT extname FROM pg_extension WHERE extname = 'pg_trgm'"), 0, 0);
    if ($trgm !== 'pg_trgm') {
        throw new RuntimeException('Expected pg_trgm extension to be installed');
    }
    pg_close($pg);

    $db = new PDO("pgsql:host=$host;port=$port;dbname=$database", $user, $password);
    $db->exec('CREATE TABLE IF NOT EXISTS acceptance (id INT PRIMARY KEY, value VARCHAR(64) NOT NULL)');
    if (isset($_GET['seed'])) {
        $db->prepare('INSERT INTO acceptance (id, value) VALUES (1, ?) ON CONFLICT (id) DO NOTHING')->execute([getenv('DDEV_SITENAME')]);
    }
} else {
    if ($host !== 'db' || (int) $port !== 3306) {
        throw new RuntimeException('Expected DDEV’s generated database settings');
    }
    $mysqli = new mysqli($host, $user, $password, $database, $port);
    if ($mysqli->query('SELECT @@GLOBAL.tx_isolation')->fetch_row()[0] !== 'READ-COMMITTED') {
        throw new RuntimeException('Drupal requires READ COMMITTED isolation');
    }
    $db = new PDO("mysql:host=$host;port=$port;dbname=$database;charset=utf8mb4", $user, $password);
    $db->exec('CREATE TABLE IF NOT EXISTS acceptance (id INT PRIMARY KEY, value VARCHAR(64) NOT NULL)');
    if (isset($_GET['seed'])) {
        $db->prepare('INSERT IGNORE INTO acceptance (id, value) VALUES (1, ?)')->execute([getenv('DDEV_SITENAME')]);
    }
}

header('Content-Type: text/plain');
echo $db->query('SELECT value FROM acceptance WHERE id=1')->fetchColumn();
