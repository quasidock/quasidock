FROM php:8.5-cli
RUN docker-php-ext-install -j"$(nproc)" bcmath exif
CMD ["php", "-r", "echo extension_loaded('bcmath') && extension_loaded('exif') ? bcadd('1.23', '4.56', 2) . PHP_EOL : 'FAIL' . PHP_EOL;"]
