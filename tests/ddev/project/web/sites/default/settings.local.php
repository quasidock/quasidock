<?php

if ($port = getenv('QUASIDOCK_DDEV_DB_PORT')) {
    $databases['default']['default']['host'] = '127.0.0.1';
    $databases['default']['default']['port'] = (int) $port;
}
