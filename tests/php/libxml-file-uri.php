<?php

// Symfony's XLIFF loader appends an absolute POSIX path to "file:///".
$file = tempnam('/tmp', 'schema with space');
$path = str_replace(' ', '%20', $file);
$uri = 'file://' . $path;
$extraSlash = 'file:///' . $path;
$xml = new DOMDocument();
$xml->loadXML('<message/>');
$schema = static fn (string $location) =>
    '<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">'
    . '<xs:include schemaLocation="' . $location . '"/></xs:schema>';
$previous = libxml_use_internal_errors(true);
try {
    // An error inside the include exposes the URI libxml actually used.
    // Checking that URI catches the UNC probe even when DNS fails quickly.
    file_put_contents($file, '<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">'
        . '<xs:element name="message" type="xs:missing"/></xs:schema>');
    foreach ([$uri, $extraSlash] as $location) {
        libxml_clear_errors();
        @$xml->schemaValidateSource($schema($location));
        $error = libxml_get_last_error();
        if (!$error || $error->file !== $uri) {
            throw new RuntimeException("Expected local schema URI $uri for $location");
        }
    }

    file_put_contents($file, '<xs:schema xmlns:xs="http://www.w3.org/2001/XMLSchema">'
        . '<xs:element name="message" type="xs:string"/></xs:schema>');
    if (!$xml->schemaValidateSource($schema($extraSlash))) {
        throw new RuntimeException('Local XML schema include failed');
    }

    $seen = null;
    libxml_set_external_entity_loader(static function ($id, $url) use (&$seen, $file) {
        $seen = $url;
        return $file;
    });
    foreach ([$extraSlash, 'file://example.invalid/schema.xsd'] as $location) {
        if (!$xml->schemaValidateSource($schema($location)) || $seen !== $location) {
            throw new RuntimeException("Custom XML loader did not receive $location");
        }
    }
} finally {
    libxml_set_external_entity_loader(null);
    libxml_clear_errors();
    libxml_use_internal_errors($previous);
    unlink($file);
}
