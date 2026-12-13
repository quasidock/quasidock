<?php
// Keep the PHP server's document root restricted to public assets.
$root = __DIR__ . '/xhgui/webroot';
$path = rawurldecode((string) parse_url($_SERVER['REQUEST_URI'], PHP_URL_PATH));
if (preg_match('~^/(css|js|fonts|img)/[a-zA-Z0-9._/-]+$~D', $path)
    && !str_contains($path, '..') && is_file($root . $path)) {
    return false;
}

$_SERVER['SCRIPT_NAME'] = '/index.php';
$_SERVER['SCRIPT_FILENAME'] = $root . '/index.php';
require $_SERVER['SCRIPT_FILENAME'];
