<?php
// The optional service starts after the web container and can be recreated.
if (($_SERVER['SCRIPT_FILENAME'] ?? '') === '/opt/ddev/health.php' || getenv('DDEV_XHPROF_MODE') !== 'xhgui') {
    return;
}

(static function () {
    $endpoint = @file_get_contents('/run/xhgui/endpoint');
    if (!$endpoint || !preg_match('/^([1-9][0-9]{0,4}) ([0-9a-f]{64})$/D', $endpoint, $matches)) {
        return;
    }

    try {
        require_once __DIR__ . '/php-profiler/autoload.php';
        $profiler = new Xhgui\Profiler\Profiler([
            'save.handler' => 'upload',
            'save.handler.upload' => [
                'url' => "http://127.0.0.1:$matches[1]/run/import",
                'token' => $matches[2],
                'timeout' => 3,
            ],
            'profiler.exclude-all-env' => true,
        ]);
        $profiler->start();
    } catch (Throwable $error) {
        error_log('XHProf initialization failed: ' . $error->getMessage());
    }
})();
