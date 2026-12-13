<?php

header('Content-Type: text/plain');
header('X-XHProf: ' . (int) extension_loaded('xhprof'));
echo "PHP-FPM ready\n";
