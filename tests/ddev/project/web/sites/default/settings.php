<?php

$databases = [];
$settings = [];

if (is_file(__DIR__ . '/settings.ddev.php')) {
    require __DIR__ . '/settings.ddev.php';
}
require __DIR__ . '/settings.local.php';
