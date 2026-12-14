<?php

// Drupal's SMTP transports bypass PHP's sendmail_path.
foreach (['localhost:1025', 'tcp://127.0.0.1:1025', '[::1]:1025'] as $address) {
    $socket = stream_socket_client($address, $errno, $error, 3);
    if (!$socket || stream_socket_get_name($socket, true) !== getenv('MP_SMTP_BIND_ADDR')) {
        throw new RuntimeException("$address did not reach this project's SMTP listener");
    }
    stream_set_timeout($socket, 3);
    if (!str_starts_with(fgets($socket), '220 ')) {
        throw new RuntimeException("Missing SMTP greeting from $address");
    }
    fwrite($socket, "QUIT\r\n");
    fclose($socket);
}

$subject = $_GET['subject'] ?? 'DDEV Mailpit smoke';
if (!mail('receiver@example.test', $subject, 'Captured by QuasiDock Mailpit.')) {
    http_response_code(500);
    echo "mail failed\n";
    exit(1);
}
echo "sent\n";
