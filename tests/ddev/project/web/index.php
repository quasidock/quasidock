<?php

$port = (int) getenv('QUASIDOCK_DDEV_DB_PORT');
$db = new PDO("mysql:host=127.0.0.1;port=$port;dbname=db;charset=utf8mb4", 'db', 'db');
if ($db->query('SELECT @@GLOBAL.tx_isolation')->fetchColumn() !== 'READ-COMMITTED') {
    throw new RuntimeException('Drupal requires READ COMMITTED isolation');
}
$db->exec('CREATE TABLE IF NOT EXISTS acceptance (id INT PRIMARY KEY, value VARCHAR(32) NOT NULL)');
if (isset($_GET['seed'])) {
    $db->exec("INSERT IGNORE INTO acceptance (id, value) VALUES (1, 'persistent-row')");
}
header('Content-Type: text/plain');
echo $db->query('SELECT value FROM acceptance WHERE id=1')->fetchColumn();
