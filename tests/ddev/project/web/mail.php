<?php
$subject = $_GET['subject'] ?? 'DDEV Mailpit smoke';
if (!mail('receiver@example.test', $subject, 'Captured by QuasiDock Mailpit.')) {
    http_response_code(500);
    echo "mail failed\n";
    exit(1);
}
echo "sent\n";
