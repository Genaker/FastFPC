<?php
/**
 * The key of a page exactly as Magento makes it, for the tests: php magento.php new|old <url> [value of X-Magento-Vary]
 * "new" is Identifier::getValue() of 2.4.8, "old" the one of 2.4.7. Laminas parses the query as parse_str() does.
 */
[, $version, $url] = $argv;
$vary = $argv[3] ?? null;
$isSecure = str_starts_with($url, 'https:');
if ($version === 'old') {
    echo sha1(json_encode([$isSecure, $url, $vary]));
    exit;
}
parse_str((string) parse_url($url, PHP_URL_QUERY), $query);
ksort($query);
echo sha1(json_encode([$isSecure, strtok($url, '?'), $query ? http_build_query($query) : '', $vary]));
