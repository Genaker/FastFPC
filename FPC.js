import http from "http";
import Redis from "ioredis";
import NodeCache from "node-cache";
import dotenv from "dotenv";
//import { gunzipSync } from "zlib";
import { unzip } from "zlib";
import crypto from "crypto";

dotenv.config();

const corePrefix = "zc:k:";
const PREFIX = process.env.PREFIX || 'b30_';
const prefix = corePrefix + PREFIX;
// a program for one store of many: the same values as nginx gives to PHP
const STORE = Object.fromEntries(["MAGE_RUN_TYPE", "MAGE_RUN_CODE"].filter(name => process.env[name]).map(name => [name, process.env[name]]));

const redis = new Redis({
    host: process.env.REDIS_HOST || "127.0.0.1",
    port: parseInt(process.env.REDIS_PORT) || 6379,
    password: process.env.REDIS_PASSWORD || undefined,
    db: parseInt(process.env.REDIS_DB ?? 11),
});

// Config Options
const DEBUG = getEnvBoolean("DEBUG", false);
const USE_CACHE = getEnvBoolean("USE_CACHE", false); // Enable in-memory cache
const CACHE_TTL = parseInt(process.env.CACHE_TTL) || 60;
const IGNORED_URLS = ["/customer", "/media", "/admin", "/checkout"];
const HTTPS = getEnvBoolean("HTTPS", true);
const HOST = process.env.HOST || false;
const MINIFY = getEnvBoolean("MINIFY");
const USE_STALE = getEnvBoolean("USE_STALE", true);

// APCu Equivalent (Node.js in-memory cache)
const cache = new NodeCache({ stdTTL: CACHE_TTL }); // 5 min cache

if (USE_STALE) {
    cache.on("del"/*expired*/, (key, value) => {
        console.log("EXPIRED:" + key);
        value.expired = true;
        cache.set(key, value, CACHE_TTL * 10);
    });
}

// Start HTTP Server
const server = http.createServer(async (req, res) => {
    const startTime = process.hrtime();

    if (!isCached(req)) {
        if (DEBUG) {
            res.setHeader("Fast-Cache", "FALSE");
            console.log("URL:" + req.url);
        }
        return sendNotFound(res);
    }

    try {
        const cacheKeys = getCacheKeys(req);
        const cacheKey = cacheKeys[0];
        if (DEBUG) {
            res.setHeader("FPC-KEY", cacheKey);
            console.log("KEY:" + cacheKey);
        }

        // Try APCu like (NodeCache) First
        var cacheInfo = null;
        let cachedPage = USE_CACHE ? cache.get(cacheKey) : null;
        if (cachedPage) {
            cacheInfo = getCacheInfo(cacheKey);
            res.setHeader("Node-Cache", "true");
            console.log('NodeCACHE: HIT');
        } else if (USE_STALE) {
            // when cache expired we need check stale twice 
            cachedPage = cache.get(cacheKey)
            if (cachedPage) {
                cacheInfo = getCacheInfo(cacheKey);
                res.setHeader("Node-Stale", "true");
                console.log('NodeCACHE: STALE');
            } else {
                console.log('NodeCACHE: MISS');
            }
        }

        if (!cachedPage) {
            const redisStartTime = process.hrtime();
            cachedPage = await getRedisValue(cacheKeys, "d");
            const redisEndTime = process.hrtime(redisStartTime);
            const redisTimeMs = (redisEndTime[1] / 1e6).toFixed(2);
            if (DEBUG) res.setHeader("Server-Timing", `redis;dur=${redisTimeMs}`);

            if (!cachedPage) {
                if (DEBUG) res.setHeader("Fast-Cache", "MISS");
                return sendNotFound(res);
            }

            if (USE_CACHE) cache.set(cacheKey, cachedPage, CACHE_TTL);
        } else {
            if (DEBUG) res.setHeader("Fast-Cache", "HIT (NodeCACHE)");
        }

        // Set Cached Headers
        if (cachedPage.headers) {
            for (const [header, value] of Object.entries(cachedPage.headers)) {
                // the length and the encoding are of another body
                if (!/^(content-length|content-encoding|transfer-encoding|connection)$/i.test(header)) res.setHeader(header, value);
            }
        }

        let content = cachedPage.content;
        if (MINIFY && !cachedPage.minified) {
            (async () => {
            content = await minifyHTML(content);
                cachedPage.content = content;
                cachedPage.minified = true;
                if (USE_CACHE) cache.set(cacheKey, cachedPage, CACHE_TTL);
                //ToDo: resave minified to Redis ;)
            })();
        }

        // Measure Total Execution Time
        const endTime = process.hrtime(startTime);
        const fpcTimeMs = (endTime[1] / 1e6).toFixed(2);
        res.setHeader("Server-Timing", `fpc;dur=${fpcTimeMs}`);

        console.log("FPC-TIME:[" + req.url + "]->" + (endTime[1] / 1e6).toFixed(2) + "ms");

        if (!res.hasHeader("Content-Type")) res.setHeader("Content-Type", "text/html; charset=UTF-8");
        // Magento keeps the page "404 Not Found" too
        res.writeHead(Number(cachedPage.status_code) || 200);

        if (USE_STALE && cacheInfo !== null && cacheInfo.stale) {
            (async () => {
                try {
                    console.log('Fetched new data');
                    const newContent = await fetchOriginalData(req, {'Refresh': '1'});
                    if (newContent) {
                        let oldCache = cache.get(cacheKey);
                        let newCache = await getRedisValue(cacheKeys, "d");
                        if (oldCache && newCache) {
                            // Update the cache with new data
                            console.log('SET new data');
                            cache.set(cacheKey, newCache, CACHE_TTL);
                        }
                    }
                } catch (error) {
                    console.error('Error fetching new data:', error);
                }
            })();
        }
        console.log('----Response Return---');
        res.end(content);
    } catch (err) {
        if (DEBUG) {
            console.error("FPC Error:", err);
        }
        sendNotFound(res);
    }
});

// Function to Check if Request is Cacheable
function isCached(req) {
    if (req.method !== "GET") return false;
    // Bypass cache for refresh requests
    if (req.headers["refresh"] === "1") return false;
    return !IGNORED_URLS.some(url => req.url.startsWith(url));
}

// Parameters of advertisements, the same as in Magento\Framework\App\PageCache\Identifier
const MARKETING = /&?(?:_branch_match_id|_bta_[a-z]+|_ga|_gl|_ke|_kx|campid|ceneo_cid|clickId|cof|customid|cx|dclid|dm_i|ef_id|epik|fbclid|gad_source|gbraid|gclid|gclsrc|gdf[a-z]+|hsa_[a-z]+|igshid|mc_[a-z]+|mk[a-z]{3}|msclkid|(?:mtm|matomo)_[a-z]+|pcrid|p(?:iwi)?k_[a-z]+|redirect(?:_log)?_mongo_id|s_kwcid|sb_referer_host|ScCid|siteurl|snrai_[a-z]+|srsltid|tduid|trk_[a-z]+|utm_[a-z]+|wbraid|zanpid)=[^&]+/g;

// The keys of the page as Magento makes them, the best one first. New versions (2.4.9) keep the address and the sorted parameters
// apart, older ones the whole address. The parameters of an advertisement change nothing, so the page without them is good too.
function getCacheKeys(req) {
    const isHttps = req.headers["x-forwarded-proto"] === "https" || HTTPS;
    const vary = getCookie(req, "X-Magento-Vary");
    const url = getUrl(req);
    const clean = url.replace(MARKETING, "");
    const [address, query = ""] = split(clean);
    const sorted = [sortQuery(split(url)[1] || ""), sortQuery(query)].filter(one => one !== null);
    const data = [...sorted.map(one => [isHttps, address, one, vary]), [isHttps, clean, vary], [isHttps, clean.replace(/\?$/, ""), vary]];
    if (!Object.keys(STORE).length) return [...new Set(data.map(hashData))];
    // since 2.4.8 the store is also in what is hashed
    const store = Object.entries(STORE).map(([name, value]) => `${name}=${value}|`).join("");
    return [...new Set(data.flatMap(one => [hashData({ ...one, ...STORE }), hashData(one)]))]
        .map(key => (store + key).toUpperCase().replaceAll(".", "__").replace(/[^A-Z0-9_]/g, "_"));
}

function split(url) {
    const place = url.indexOf("?");
    return place < 0 ? [url] : [url.slice(0, place), url.slice(place + 1)];
}

// ksort() and http_build_query() of PHP; null for a list such as a[]=1, that page comes from Magento
function sortQuery(query) {
    const found = new Map(new URLSearchParams(query));
    if ([...found.keys()].some(name => /[\[\]. ]|^\d+$/.test(name))) return null;
    const encode = text => encodeURIComponent(text).replace(/[!'()*~]/g, c => "%" + c.charCodeAt(0).toString(16).toUpperCase()).replace(/%20/g, "+");
    return [...found.keys()].sort((a, b) => (a < b ? -1 : 1)).map(name => `${encode(name)}=${encode(found.get(name))}`).join("&");
}

function getCookie(req, name) {
    const found = (req.headers.cookie || "").split(/;\s*/).find(one => one.startsWith(name + "="));
    return found ? decodeURIComponent(found.slice(name.length + 1)) : null;
}

// Get Full Request URL
function getUrl(req) {
    let scheme = req.headers["x-forwarded-proto"] || "http";
    if (HTTPS) {
        scheme = "https";
    }
    let host = req.headers.host;
    if (HOST) {
        host = HOST;
    }
    // [true,"https:\/\/react-luma.cnxt.link\/",null]
    const url = (scheme + "://" + host + req.url)
    if (DEBUG) {
        console.log(JSON.stringify(url));
    }
    return url;
}

// Generate SHA1 Hash for Cache Keys
function hashData(data) {
    // to match PHP json_encode
    var jsonString = JSON.stringify(data).replace(/\//g, "/")
        .replace(/\//g, "\\/") // Escape slashes like PHP (\/)
        .replace(/[\u007f-\uffff]/g, c => `\\u${c.charCodeAt(0).toString(16).padStart(4, "0")}`); // Unicode fix

    if (DEBUG) {
        console.log("HASH-DATA:" + jsonString);
    }

    return crypto.createHash("sha1").update(jsonString).digest("hex").toUpperCase();
}

// Send 404 Not Found Response
function sendNotFound(res) {
    res.writeHead(406, { "Content-Type": "application/json" });
    res.end(JSON.stringify({ error: "Not Cached" }));
}

async function getRedisValue(keys, field = "d") {
    try {
        // all with one request; as bytes, because a compressed page is no text
        const pipeline = redis.pipeline();
        // Magento before 2.4.9, and since then
        keys.forEach(key => pipeline.hgetBuffer(prefix + key, field).getBuffer(`${PREFIX}:${key}`));
        const found = (await pipeline.exec()).map(([error, value]) => error ? null : value).find(Boolean);
        console.log("HGET:", Boolean(found));
        const page = found ? JSON.parse(await uncompress(found)) : null;
        return typeof page?.content === "string" ? page : false;
    } catch (err) {
        console.error("Redis Error:", err);
        return false;
    }
}

function getEnvBoolean(key, defaultValue) {
    return process.env[key]?.toLowerCase() === "true"
        ? true
        : process.env[key]?.toLowerCase() === "false"
            ? false
            : defaultValue;
};

// What Magento 2.4.9 writes before a compressed page
const COMPRESSED = Buffer.from("CACHE_COMPRESSION");

// Magento 2.4.9 keeps an array of PHP, made by serialize() or igbinary, with the page first in it: a:4:{s:4:"data";s:13:"...
function takeData(page) {
    const found = /^a:\d+:\{s:4:"data";s:(\d+):"/.exec(page.subarray(0, 60).toString("latin1"));
    if (found) return page.subarray(found[0].length, found[0].length + Number(found[1]));
    if (page.length > 16 && page.readUInt32BE(0) === 2 && page.subarray(6, 12).equals(Buffer.from("\x11\x04data", "latin1"))) {
        const size = { 0x11: 1, 0x12: 2, 0x13: 4 }[page[12]];
        if (size) return page.subarray(13 + size, 13 + size + page.readUIntBE(13, size));
    }
    return page;
}

// Magento writes "gz:" and two bytes more before what gzcompress() has made
function uncompress(page) {
    return new Promise((resolve, reject) => {
        page = takeData(page);
        if (page.subarray(0, COMPRESSED.length).equals(COMPRESSED)) {
            return unzip(page.subarray(COMPRESSED.length), (err, text) => err ? reject(err) : resolve(text.toString()));
        }
        if (!/^(gz|zc)$/.test(page.subarray(0, 2).toString("latin1"))) {
            return resolve(page.toString());
        }
        unzip(page.subarray(5), (err, text) => err ? reject(err) : resolve(text.toString()));
    });
}

async function minifyHTML(htmlContent) {
    // only who wants it needs this package
    const { minify } = await import("html-minifier-terser");
    return await minify(htmlContent, {
        collapseWhitespace: true,  // Remove unnecessary spaces
        removeComments: true,      // Remove HTML comments
        removeRedundantAttributes: true, // Remove default attributes (e.g., `<input type="text">`)
        removeEmptyAttributes: true, // Remove empty attributes
        minifyCSS: true,  // Minify inline CSS
        minifyJS: true,   // Minify inline JS
    });
}

// Function to get the TTL and saved time of a cached object
function getCacheInfo(key) {
    const now = Date.now();
    const ttl = cache.getTtl(key); // Get the TTL of the key timestamp when expired 
    let stale = false;
    if (cache.get(key).expired) {
        stale = true;
    }

    if (ttl !== undefined) {
        console.log(`Key: ${key}`);
        console.log(`TTL: ${ttl} ms`);
        console.log(`Expired:`, stale);
    } else {
        //console.log(`Key: ${key} not found in cache.`);
    }
    return {stale, ttl}
}

// Function to fetch original data with additional headers
async function fetchOriginalData(req, additionalHeaders = {}) {
    try {
        const url = getUrl(req);
        const originalHeaders = req.headers;
        // Merge original headers with additional headers
        const headers = { ...originalHeaders, ...additionalHeaders };

        const response = await fetch(url, { headers });
        if (!response.ok) {
            return false;
        }
        return response;
    } catch (error) {
        console.error('Error fetching data:', error);
        return null;
    }
}

// Start Server
const PORT = process.env.PORT || 3001;
server.listen(PORT, () => console.log(`🚀 Node.js FPC Server running on port ${PORT}`));
