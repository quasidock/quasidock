<?php
declare(strict_types=1);

$listen = getenv('XHGUI_LISTEN');
$url = getenv('XHGUI_URL');
$browser = true;
foreach (array_slice($argv, 1) as $arg) {
    if ($arg === '--no-browser') {
        $browser = false;
    } elseif (str_starts_with($arg, '--listen=')) {
        $listen = substr($arg, 9);
        $url = "http://$listen/";
    } else {
        fwrite(STDERR, "usage: xhgui [--listen=host:port] [--no-browser]\n");
        exit(2);
    }
}

if (!preg_match('/^([a-z0-9.-]+):([1-9][0-9]{0,4})$/iD', $listen, $parts) || $parts[2] > 65535) {
    fwrite(STDERR, "xhgui: expected host:port\n");
    exit(2);
}

$server = proc_open(
    [PHP_BINARY, '-S', $listen, '-t', __DIR__ . '/xhgui/webroot', __DIR__ . '/router.php'],
    [STDIN, STDOUT, STDERR], $pipes
);
if (!$server) {
    exit(1);
}
echo "XHGui is at $url\n";
if ($browser) {
    for ($i = 0; $i < 50; ++$i) {
        $socket = @fsockopen($parts[1], (int) $parts[2], $errno, $error, 0.2);
        if ($socket) {
            fclose($socket);
            $explorer = proc_open(['explorer.exe', $url], [], $pipes);
            if ($explorer) {
                proc_close($explorer);
            }
            break;
        }
        usleep(100000);
    }
}
exit(proc_close($server));
