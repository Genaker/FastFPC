<?php
/**
 * What Magento does, for the tests.
 *
 *   php magento.php new|old <url> [value of X-Magento-Vary]   the key of a page
 *   php magento.php serialize|igbinary                        the entry of Magento 2.4.9 with the page from the standard input
 *
 * "new" is Identifier::getValue() of 2.4.9, "old" the one of 2.4.4 - 2.4.8. Laminas parses the query as parse_str() does.
 * MAGE_RUN_TYPE and MAGE_RUN_CODE in the environment are what nginx says about the store (IdentifierForSave of 2.4.8 and its plugin).
 */
[, $version] = $argv;
if (in_array($version, ['serialize', 'igbinary'], true)) {
    $page = stream_get_contents(STDIN);
    if (strlen($page) > 2048) {
        $page = 'CACHE_COMPRESSION' . gzcompress($page);
    }
    $entry = ['data' => $page, 'tags' => ['CAT_P_1', 'FPC'], 'mtime' => time(), 'expire' => time() + 86400];
    echo $version === 'igbinary' ? igbinary_serialize($entry) : serialize($entry);
    exit;
}
$url = $argv[2];
$vary = $argv[3] ?? null;
$store = array_filter(['MAGE_RUN_TYPE' => getenv('MAGE_RUN_TYPE'), 'MAGE_RUN_CODE' => getenv('MAGE_RUN_CODE')]);
$prefix = implode('', array_map(fn ($name, $value) => "{$name}={$value}|", array_keys($store), $store));
$id = fn (array $data) => preg_replace('/[^A-Z0-9_]/', '_', str_replace('.', '__', strtoupper($prefix . sha1(json_encode($data + $store)))));
$isSecure = str_starts_with($url, 'https:');
if ($version === 'old') {
    echo $id([$isSecure, $url, $vary]);
    exit;
}
parse_str((string) parse_url($url, PHP_URL_QUERY), $query);
ksort($query);
echo $id([$isSecure, strtok($url, '?'), $query ? http_build_query($query) : '', $vary]);
