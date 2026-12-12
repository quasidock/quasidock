<?php

// Exercise the JPEG to WebP conversion used by Drupal's Umami image styles.
$directory = __DIR__ . '/sites/default/files';
$source = $directory . '/source.jpg';
$derivative = $directory . '/derivative.webp';
if (!is_dir($directory) && !mkdir($directory, 0777, TRUE)) {
    throw new RuntimeException('Could not create the public files directory');
}
if (!imagejpeg(imagecreatetruecolor(16, 12), $source)) {
    throw new RuntimeException('Could not write the JPEG');
}
$image = imagecreatefromjpeg($source);
$thumbnail = $image === FALSE ? FALSE : imagescale($image, 8);
if ($thumbnail === FALSE || !imagewebp($thumbnail, $derivative)) {
    throw new RuntimeException('Could not generate the WebP derivative');
}
$info = getimagesize($derivative);
if ($info === FALSE || $info[0] !== 8 || $info[1] !== 6 || $info[2] !== IMAGETYPE_WEBP) {
    throw new RuntimeException('Incorrect WebP derivative');
}
header('Content-Type: image/webp');
readfile($derivative);
