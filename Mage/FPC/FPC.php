<?php

/**
 * Improved Magento Full Page Cache (FPC)
 * 
 * - Uses native PHP Redis extension for speed.
 * - Optionally uses APCu for in-memory caching.
 * - Designed for CLI-free, fast, and simple deployment.
 * 
 * Requirements:
 * - PHP Redis extension (https://github.com/phpredis/phpredis)
 * - (Optional) APCu extension
 * 
 * @author Your Name
 */

class FPC
{
    public const REDIS_PREFIX = 'zc:k:';

    /** What Magento 2.4.9 writes before a compressed page */
    public const COMPRESSED = 'CACHE_COMPRESSION';

    /** Parameters of advertisements, the same as in Magento\Framework\App\PageCache\Identifier */
    public const MARKETING = '_branch_match_id|_bta_[a-z]+|_ga|_gl|_ke|_kx|campid|ceneo_cid|clickId|cof|customid|cx|dclid|dm_i|ef_id|epik|fbclid|gad_source|gbraid|gclid|gclsrc|gdf[a-z]+|hsa_[a-z]+|igshid|mc_[a-z]+|mk[a-z]{3}|msclkid|(?:mtm|matomo)_[a-z]+|pcrid|p(?:iwi)?k_[a-z]+|redirect(?:_log)?_mongo_id|s_kwcid|sb_referer_host|ScCid|siteurl|snrai_[a-z]+|srsltid|tduid|trk_[a-z]+|utm_[a-z]+|wbraid|zanpid';

    public $debug = false;
    public $apcu = false;

    // URLs to ignore for caching (e.g., customer, admin, checkout)
    public $ignoreURL = [
        '/customer',
        '/media',
        '/admin',
        '/checkout'
    ];

    public function __construct(bool $debug = false, bool $apcu = false)
    {
        if ($apcu && !function_exists('apcu_enabled')) {
            header('FPC-APCU: APCU extension is not installed');
            $apcu = false;
        }
        $this->debug = $debug;
        $this->apcu = $apcu;
    }

    /**
     * Main entry point: checks cache and serves if available.
     */
    public function fly()
    {
        $time_start = microtime(true);
        $request = $_SERVER;

        if (!$this->isCached($request)) {
            if (isset($request['REQUEST_METHOD']) && $this->debug) {
                @header('Fast-Cache: FALSE');
            }
            return false;
        }

        // We are usin native PHP Redis we are not using Magento Framework
        // if you don't have native redis instaleed this extension will not work
        if (!class_exists('\Redis')) {
            if ($this->debug) header('FPC-ERROR: PHP Redis Extension is not installed');
            return false;
        }

        // Try to load Magento config (supporting multiple possible locations)
        $config = @include __DIR__ . '/../../../../app/etc/env.php';
        if (!$config) {
            //For Composer Folder ToDO: remove src from the composer to make app = to vendor
            $config = @include __DIR__ . '/../../../../../app/etc/env.php';
        }

        if (!$config && !empty($request['DOCUMENT_ROOT'])) {
            $config = @include $request['DOCUMENT_ROOT'] . '/../app/etc/env.php';
        }

        if (!$config) {
            // check include path
            if ($this->debug) header('FPC-ERROR: Config not found');
            return false;
        }

        // Check for Redis config in Magento env.php
        if (
            !isset($config['cache']['frontend']['page_cache']['backend_options']['server']) ||
            !isset($config['cache']['frontend']['page_cache']['backend_options']['port'])
        ) {
            if ($this->debug) header('FPC-ERROR: Redis config is not set');
            return false;
        }

        try {
            $options = $config['cache']['frontend']['page_cache']['backend_options'];
            $redisLoc = new \Redis();
            $redisLoc->pconnect($options['server'], (int) $options['port'], 1.0, 'FPC');
            if (!empty($options['password'])) {
                $redisLoc->auth($options['password']);
            }

            $prefix = self::REDIS_PREFIX . @$config['cache']['frontend']['page_cache']['id_prefix'];
            $cacheKeys = $this->getCacheKeys($request);
            $cacheKey = $cacheKeys[0];
            if ($this->debug) header('FPC-KEY: ' . $cacheKey);

            // Try APCu first if enabled
            $apcu_value = false;
            if ($this->apcu && function_exists('apcu_fetch')) {
                $apcu_value = apcu_fetch($cacheKey);
            }

            if ($apcu_value === false) {

                $timeRedisStart = microtime(true);

                $pipeline = $redisLoc->multi(\Redis::PIPELINE)->select((int) ($options['database'] ?? 0));
                foreach ($cacheKeys as $key) {
                    // Magento before 2.4.9, and since then
                    $pipeline->hget($prefix . $key, 'd')->get(($config['cache']['frontend']['page_cache']['id_prefix'] ?? '') . ':' . $key);
                }
                $found = array_filter(array_slice($pipeline->exec(), 1), 'is_string');
                $page = $found ? reset($found) : false;

                $timeRedisEnd = microtime(true);
                if ($this->debug) header('Redis-Time: ' . ($timeRedisEnd - $timeRedisStart));

                if ($page === false) {
                    if ($this->debug) header('Fast-Cache: MISS');
                    return false;
                }

                $page = $this->uncompress($page);
                if ($page === false) return false;

                $page = json_decode($page, true);
                if (!isset($page['content'])) {
                    return false;
                }
                if ($this->apcu && function_exists('apcu_add')) {
                    apcu_add($cacheKey, $page);
                }
            } else {
                // Value from APCU;
                $page = $apcu_value;
            }

            if ($this->debug) header('Fast-Cache: HIT');
            $time_end = microtime(true);
            if ($this->debug) header('FPC-TIME: ' . ($time_end - $time_start));

            // Magento keeps the page "404 Not Found" too
            http_response_code((int) ($page['status_code'] ?? 200));

            // Output headers from cache
            if (isset($page['headers']) && is_array($page['headers'])) {
                foreach ($page['headers'] as $header => $value) {
                    foreach ((array) $value as $one) {
                        header($header . ': ' . $one, false);
                    }
                }
            }

            echo $page['content'];
            // Output cached page and die 
            die();
        } catch (\Throwable $e) {
            if ($this->debug) header('FPC-ERROR: Exception');
            // Optionally log $e->getMessage() somewhere
            return false;
        }
    }

    // https://github.com/magento/magento2/blob/ba89f12cb331ffe8c9b9cb952ef15eccf762329e/app/code/Magento/PageCache/etc/varnish6.vcl#L121
    // https://github.com/magento/magento2/blob/9544fb243d5848a497d4ea7b88e08609376ac39e/lib/internal/Magento/Framework/App/PageCache/Identifier.php
    /**
     * The key of the page, as Magento makes it. New versions (2.4.9) keep the address and the sorted parameters apart, older ones the
     * whole address. The parameters of an advertisement change nothing, so the page without them is good too.
     *
     * @return string[] the best one first
     */
    public function getCacheKeys(array $request): array
    {
        $isHttps = $this->HTTPShema($request) === 'https';
        $vary = $_COOKIE['X-Magento-Vary'] ?? null;
        $url = $this->getUrl($request);
        $clean = preg_replace('/&?(?:' . self::MARKETING . ')=[^&]+/', '', $url);
        [$address, $query] = array_pad(explode('?', $clean, 2), 2, '');

        $data = [
            [$isHttps, $address, $this->sortQuery((string) parse_url($url, PHP_URL_QUERY)), $vary],
            [$isHttps, $address, $this->sortQuery($query), $vary],
            // https://github.com/magento/magento2/blob/2.4.7/lib/internal/Magento/Framework/App/PageCache/Identifier.php
            [$isHttps, $clean, $vary],
            // with "?" left alone after a parameter was taken out
            [$isHttps, rtrim($clean, '?'), $vary],
        ];
        if ($this->debug) {
            header('HASH-DATA: ' . json_encode($data[0]));
        }

        // nginx says which store it is: every store has its own pages
        $store = array_filter(['MAGE_RUN_TYPE' => $request['MAGE_RUN_TYPE'] ?? '', 'MAGE_RUN_CODE' => $request['MAGE_RUN_CODE'] ?? '']);
        $prefix = '';
        foreach ($store as $name => $value) {
            $prefix .= "{$name}={$value}|";
        }
        $keys = [];
        foreach ($data as $one) {
            $keys[] = sha1(json_encode($one + $store)); // since 2.4.8 the store is also in what is hashed
            $keys[] = sha1(json_encode($one));
        }

        // as Magento writes an ID
        return array_values(array_unique(array_map(fn ($key) => preg_replace('/[^A-Z0-9_]/', '_', str_replace('.', '__', strtoupper($prefix . $key))), $keys)));
    }

    private function sortQuery(string $query): string
    {
        parse_str($query, $parameters);
        ksort($parameters);

        return http_build_query($parameters);
    }

    /**
     * Detect HTTP/HTTPS scheme from request.
     */
    public function HTTPShema(array $request): string
    {
        if (isset($request['HTTP_X_FORWARDED_PROTO'])) {
            return $request['HTTP_X_FORWARDED_PROTO'];
        } elseif (isset($request['HTTP_CLOUDFRONT_FORWARDED_PROTO'])) {
            return $request['HTTP_CLOUDFRONT_FORWARDED_PROTO'];
        } elseif (isset($request['REQUEST_SCHEME'])) {
            return $request['REQUEST_SCHEME'];
        }
        return 'http';
    }

    /**
     * Build the full request URL.
     */
    public function getUrl(array $request): string
    {
        //$query = $request['QUERY_STRING'] === '' ? '' : '?' . $request['QUERY_STRING'];
        $shema = $this->HTTPShema($request);
        return $shema . '://' . $request['HTTP_HOST'] . $request['REQUEST_URI'];
    }

    /**
     * Uncompress page data if needed.
     */
    public function uncompress($page)
    {
        // Magento 2.4.9: an array of PHP with the page in "data"
        if (str_starts_with($page, 'a:') || str_starts_with($page, "\x00\x00\x00\x02")) {
            $isIgbinary = $page[0] !== 'a';
            if ($isIgbinary && !function_exists('igbinary_unserialize')) {
                return false;
            }
            $entry = $isIgbinary ? @igbinary_unserialize($page) : @unserialize($page, ['allowed_classes' => false]);
            $page = is_array($entry) && is_string($entry['data'] ?? null) ? $entry['data'] : '';
            if (str_starts_with($page, self::COMPRESSED)) {
                return @gzuncompress(substr($page, strlen(self::COMPRESSED)));
            }
        }

        $arch = substr($page, 0, 2);

        if ($arch === 'gz' || $arch === 'zc') {
            return @gzuncompress(substr($page, 5));
        } elseif ($arch === '{"') {
            return $page;
        } else {
            if ($this->debug) header('FPC-ERROR: Unsupported Compression method - ' . $arch);
            return false;
        }
    }

    /**
     * Check if the current request is cacheable.
     */
    public function isCached($request)
    {
        // check cache only GET method
        if (!isset($request['REQUEST_METHOD']) || $request['REQUEST_METHOD'] !== 'GET')
            return false;

        foreach ($this->ignoreURL as $url) {
            if (strpos($request['REQUEST_URI'], $url) === 0)
                return false;
        }
        return true;
    }
}

// Instantiate and run FPC. FPC_DEBUG=1 (fastcgi_param or an environment variable) adds headers about what it does
$FPC = new FPC(!empty($_SERVER['FPC_DEBUG'] ?? getenv('FPC_DEBUG')));
$FPC->fly();
