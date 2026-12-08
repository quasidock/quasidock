<?php
// The upstream PHAR packer uses the current time for every manifest entry.
// Normalize the installed CLI archive and regenerate its SHA-1 signature.
declare(strict_types=1);

$path = $argv[1];
$archive = file_get_contents($path);
$stubEnd = "__HALT_COMPILER(); ?>\r\n";
$signatureTrailer = pack('V', Phar::SHA1) . 'GBMB';
if ($archive === false || ($stub = strpos($archive, $stubEnd)) === false
    || !str_ends_with($archive, $signatureTrailer)) {
    throw new RuntimeException("Unexpected PHAR format in $path");
}

$payload = substr($archive, 0, -28);
if (sha1($payload, true) !== substr($archive, -28, 20)) {
    throw new RuntimeException("Invalid PHAR signature in $path");
}

// Length, file count, API version, flags, alias and global metadata.
$offset = $stub + strlen($stubEnd);
[$length, $entries] = array_values(unpack('V2', $payload, $offset));
$manifestEnd = $offset + 4 + $length;
$offset += 14;
for ($i = 0; $i < 2; $i++) {
    $offset += 4 + unpack('V', $payload, $offset)[1];
}
$timestamp = pack('V', (int) getenv('SOURCE_DATE_EPOCH'));
for ($i = 0; $i < $entries; $i++) {
    // Name length, name and uncompressed size precede the timestamp.
    $offset += 8 + unpack('V', $payload, $offset)[1];
    $payload = substr_replace($payload, $timestamp, $offset, 4);
    $offset += 20 + unpack('V', $payload, $offset + 16)[1];
}
if ($offset !== $manifestEnd) {
    throw new RuntimeException("Unexpected PHAR manifest in $path");
}
if (file_put_contents($path, $payload . sha1($payload, true) . $signatureTrailer) !== strlen($archive)) {
    throw new RuntimeException("Could not normalize $path");
}
