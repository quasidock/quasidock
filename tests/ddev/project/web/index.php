<?php

require __DIR__ . '/sites/default/settings.php';
$connection = $databases['default']['default'];
['host' => $host, 'port' => $port, 'database' => $database, 'username' => $user, 'password' => $password] = $connection;
if ($host !== 'db' || $port !== 3306) {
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
header('Content-Type: text/plain');
echo $db->query('SELECT value FROM acceptance WHERE id=1')->fetchColumn();
