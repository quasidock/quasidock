<?php

function quasidockProfileProbe(): string
{
    // Exceed the peak reached by the collector before profiling began.
    $payload = str_pad(getenv('DDEV_SITENAME'), 1024 * 1024);
    usleep(10000);
    return rtrim($payload);
}

header('Content-Type: text/plain');
echo quasidockProfileProbe();
