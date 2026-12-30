// The same visits for all versions: FPC=php|node|go npm test. A page is put into Redis as Magento does it, and Magento itself is a small
// server here that says "Magento" to everything. Needs Redis at REDIS_HOST:REDIS_PORT (it uses only keys of its own), php, and for Go the
// compiled program at ./fpc.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";
import { deflateSync } from "node:zlib";
import Redis from "ioredis";

const VERSION = process.env.FPC || "php";
const ROOT = path.dirname(path.dirname(fileURLToPath(import.meta.url)));
const REDIS = { host: process.env.REDIS_HOST || "127.0.0.1", port: Number(process.env.REDIS_PORT || 6379), db: 0 };
const PREFIX = `fpctest${process.pid}_`;
const HOST = "shop.test";
const PORT = 20000 + (process.pid % 4000) * 10;
const redis = new Redis({ ...REDIS, lazyConnect: true });
const folder = fs.mkdtempSync(path.join(os.tmpdir(), "fpc-"));
const programs = [];
let magento;
let asked = [];

before(async () => {
    await redis.connect();
    magento = http.createServer((req, res) => {
        let body = "";
        req.on("data", part => { body += part; });
        req.on("end", () => {
            asked.push({ method: req.method, url: req.url, body });
            const own = (req.headers.cookie || "").match(/name=(\w+)/)?.[1] || "nobody";
            if (req.url.startsWith("/moved")) res.writeHead(302, { Location: "/there" });
            else if (req.url.startsWith("/missing")) res.writeHead(404, { "Content-Type": "text/html" });
            else if (req.url.startsWith("/customer/login")) res.writeHead(200, { "Set-Cookie": ["a=1", "b=2"], "Content-Type": "text/html" });
            else if (req.url.endsWith(".css")) res.writeHead(200, { "Content-Type": "text/css" });
            res.end(`Magento for ${own}: ${req.method} ${req.url} ${body}`);
        });
    });
    await new Promise(done => magento.listen(PORT + 1, "127.0.0.1", done));
    await start(PORT);
});

after(async () => {
    programs.forEach(one => one.kill("SIGKILL"));
    magento.close();
    magento.closeAllConnections();
    const keys = await redis.keys(`zc:k:${PREFIX}*`);
    if (keys.length) await redis.del(...keys);
    redis.disconnect();
    fs.rmSync(folder, { recursive: true, force: true });
});

async function start(port, settings = {}) {
    const env = {
        ...process.env, REDIS_HOST: REDIS.host, REDIS_PORT: String(REDIS.port), REDIS_DB: "0", PREFIX, HTTPS: "false", DEBUG: "false",
        // Go asks Magento at this address; the name of the shop is in the header Host
        HOST: VERSION === "go" ? `127.0.0.1:${PORT + 1}` : "", USE_CACHE: "false", ENABLE_PROFILE: "true", PORT: String(port), ...settings,
    };
    let command;
    if (VERSION === "php") {
        // the folders of Magento, with the first line in index.php that the README asks for
        const shop = path.join(folder, String(port));
        fs.mkdirSync(path.join(shop, "app/etc"), { recursive: true });
        fs.mkdirSync(path.join(shop, "pub"));
        fs.mkdirSync(path.join(shop, "app/code/Mage/FPC"), { recursive: true });
        fs.copyFileSync(path.join(ROOT, "Mage/FPC/FPC.php"), path.join(shop, "app/code/Mage/FPC/FPC.php"));
        fs.writeFileSync(path.join(shop, "app/etc/env.php"), `<?php return ['cache' => ['frontend' => ['page_cache' => ['id_prefix' => '${PREFIX}',
            'backend_options' => ['server' => '${env.REDIS_HOST}', 'port' => '${env.REDIS_PORT}', 'database' => '${env.REDIS_DB}']]]]];`);
        fs.writeFileSync(path.join(shop, "pub/index.php"), `<?php
            $_SERVER['REQUEST_SCHEME'] = 'http'; // nginx says it
            require __DIR__ . '/../app/code/Mage/FPC/FPC.php';
            echo 'Magento for nobody: ' . $_SERVER['REQUEST_METHOD'] . ' ' . $_SERVER['REQUEST_URI'];`);
        const redisModule = process.env.PHP_REDIS ? ["-d", `extension=${process.env.PHP_REDIS}`] : [];
        command = ["php", [...redisModule, "-S", `127.0.0.1:${port}`, path.join(shop, "pub/index.php")], folder];
    } else if (VERSION === "node") {
        command = [process.execPath, [path.join(ROOT, "FPC.js")], folder];
    } else {
        command = [path.resolve(ROOT, process.env.FPC_GO || "fpc"), [], folder];
    }
    const program = spawn(command[0], command[1], { cwd: command[2], env, stdio: process.env.SHOW ? "inherit" : "ignore" });
    programs.push(program);
    for (let i = 0; i < 100; i++) {
        try {
            await visit("/is-it-up", { port });
            return;
        } catch {
            await new Promise(done => setTimeout(done, 100));
        }
    }
    throw new Error(`${VERSION} does not answer`);
}

function visit(url, { port = PORT, method = "GET", headers = {}, body } = {}) {
    return new Promise((resolve, reject) => {
        const req = http.request({ host: "127.0.0.1", port, path: url, method, agent: false, headers: { Host: HOST, ...headers } }, res => {
            const parts = [];
            res.on("data", part => parts.push(part));
            res.on("end", () => resolve({ status: res.statusCode, headers: res.headers, text: Buffer.concat(parts).toString() }));
        });
        req.on("error", reject);
        req.end(body);
    });
}

/** Saves a page as Magento does: a hash with the page in the field "d" */
async function save(url, content, { vary, version = "new", isCompressed = false, page = {}, isHttps = false } = {}) {
    // Go makes the address with HOST
    const host = VERSION === "go" ? `127.0.0.1:${PORT + 1}` : HOST;
    const key = execFileSync("php", [path.join(ROOT, "tests/magento.php"), version, `http${isHttps ? "s" : ""}://${host}${url}`, ...(vary ? [vary] : [])]).toString();
    // as json_encode() of PHP
    const json = JSON.stringify({ content, status_code: 200, headers: { "Content-Type": "text/html; charset=UTF-8", "X-Magento-Tags": "cat_p_1" }, context: {}, ...page }).replaceAll("/", "\\/");
    const value = isCompressed ? Buffer.concat([Buffer.from("gz:\x1f\x8b", "latin1"), deflateSync(json)]) : json;
    await redis.hset(`zc:k:${PREFIX}${key.toUpperCase()}`, "d", value);
}

/** The page is not taken from the cache: PHP goes on with Magento, Node.js tells nginx to ask it (406), Go asks it */
function assertFromMagento(answer, message) {
    assert.ok(!answer.text.includes("KEPT"), message);
    if (VERSION === "node") assert.equal(answer.status, 406, message);
    else assert.match(answer.text, /^Magento for/, message);
}

test("a kept page is answered, with its headers", async () => {
    await save("/bag.html", "KEPT bag, Київ & <b>");
    const answer = await visit("/bag.html");
    assert.equal(answer.text, "KEPT bag, Київ & <b>");
    assert.equal(answer.status, 200);
    assert.equal(answer.headers["x-magento-tags"], "cat_p_1");
    assert.match(answer.headers["content-type"], /^text\/html; ?charset=UTF-8$/i);
});

test("a compressed page", async () => {
    await save("/big.html", "KEPT Ґ " + "a".repeat(100000), { isCompressed: true });
    assert.equal((await visit("/big.html")).text, "KEPT Ґ " + "a".repeat(100000));
});

test("a page that nobody has kept comes from Magento", async () => {
    assertFromMagento(await visit("/unknown.html"));
});

for (const version of ["new", "old"]) {
    test(`the parameters are a part of the address, key of ${version === "new" ? "Magento 2.4.8" : "Magento 2.4.7"}`, async () => {
        const url = `/${version}-list.html`;
        await save(url, "KEPT first", { version });
        await save(`${url}?p=2&q=a+b%26c~`, "KEPT second", { version });
        assert.equal((await visit(url)).text, "KEPT first");
        assert.equal((await visit(`${url}?p=2&q=a+b%26c~`)).text, "KEPT second");
        assertFromMagento(await visit(`${url}?p=3`));
    });
    test(`an advertisement gets the kept page, key of ${version === "new" ? "Magento 2.4.8" : "Magento 2.4.7"}`, async () => {
        await save(`/${version}-sale.html`, "KEPT sale", { version });
        assert.equal((await visit(`/${version}-sale.html?utm_source=x&gclid=1`)).text, "KEPT sale");
    });
}

test("the order of the parameters does not matter in new versions", async () => {
    await save("/order.html?b=2&a=1", "KEPT order");
    assert.equal((await visit("/order.html?a=1&b=2")).text, "KEPT order");
});

test("a list in the parameters is a page of its own or comes from Magento", async () => {
    await save("/lists.html", "KEPT without a list");
    assertFromMagento(await visit("/lists.html?a[]=1"));
});

test("every customer group has its own page", async () => {
    await save("/price.html", "KEPT price of a guest");
    await save("/price.html", "KEPT price of a group", { vary: "0123abc" });
    assert.equal((await visit("/price.html")).text, "KEPT price of a guest");
    assert.equal((await visit("/price.html", { headers: { Cookie: "a=b; X-Magento-Vary=0123abc" } })).text, "KEPT price of a group");
    assertFromMagento(await visit("/price.html", { headers: { Cookie: "X-Magento-Vary=other" } }));
});

test("https behind a proxy is another address", async () => {
    await save("/safe.html", "KEPT https", { isHttps: true });
    assertFromMagento(await visit("/safe.html"));
    const answer = await visit("/safe.html", { headers: { "X-Forwarded-Proto": "https" } });
    assert.equal(answer.text, "KEPT https");
});

test("the kept page 404 stays 404, and a header can have many values", async () => {
    await save("/gone.html", "KEPT gone", { page: { status_code: 404, headers: { Link: ["<a>", "<b>"] } } });
    const answer = await visit("/gone.html");
    assert.equal(answer.status, 404);
    assert.equal(answer.text, "KEPT gone");
    assert.match(answer.headers.link, /<a>.*<b>/);
});

test("without headers PHP writes a list", async () => {
    await save("/bare.html", "KEPT bare", { page: { headers: [] } });
    assert.equal((await visit("/bare.html")).text, "KEPT bare");
});

test("what is not for everybody is never answered from the cache", async () => {
    for (const url of ["/customer/account", "/checkout/cart", "/admin/x"]) {
        await save(url, "KEPT secret");
        assertFromMagento(await visit(url), url);
    }
    await save("/form.html", "KEPT form");
    assertFromMagento(await visit("/form.html", { method: "POST", body: "x=1" }));
});

test("a broken entry does not break the page", async () => {
    for (const value of ["", "gz", "gz:\x1f\x8bnonsense", "{\"a\":1}", "[]", "{broken"]) {
        const own = execFileSync("php", [path.join(ROOT, "tests/magento.php"), "new", `http://${VERSION === "go" ? `127.0.0.1:${PORT + 1}` : HOST}/broken.html`]).toString();
        await redis.hset(`zc:k:${PREFIX}${own.toUpperCase()}`, "d", Buffer.from(value, "latin1"));
        assertFromMagento(await visit("/broken.html"), JSON.stringify(value));
    }
});

test("without debugging nothing about the server is told", async () => {
    await save("/quiet.html", "KEPT quiet");
    const answer = await visit("/quiet.html");
    for (const name of ["hash-data", "fpc-key"]) assert.equal(answer.headers[name], undefined, name);
    assert.ok(!(await visit("/quiet.html?testFPC=1")).text.includes("REDIS_HOST"));
});

test("without Redis the shop works", async () => {
    await start(PORT + 2, { REDIS_PORT: "1", ...(VERSION === "go" ? { USE_CACHE: "false" } : {}) });
    assertFromMagento(await visit("/unknown.html", { port: PORT + 2 }));
});

test("the memory of the program", { skip: VERSION === "php" && "PHP keeps nothing between two pages" }, async () => {
    await start(PORT + 3, { USE_CACHE: "true" });
    await save("/memory.html", "KEPT in the memory");
    assert.equal((await visit("/memory.html", { port: PORT + 3 })).text, "KEPT in the memory");
    await redis.del(...await redis.keys(`zc:k:${PREFIX}*`));
    const again = await visit("/memory.html", { port: PORT + 3 });
    assert.equal(again.text, "KEPT in the memory");
    assert.equal(again.headers["x-magento-tags"], "cat_p_1");
});

test("Go passes everything else to Magento and back", { skip: VERSION !== "go" && "only Go is in front of Magento" }, async () => {
    asked = [];
    assert.match((await visit("/list.html?p=2&a[]=1")).text, /GET \/list\.html\?p=2&a\[\]=1/);
    assert.match((await visit("/checkout/cart/add", { method: "POST", body: "product=5" })).text, /POST \/checkout\/cart\/add product=5/);
    const moved = await visit("/moved");
    assert.deepEqual([moved.status, moved.headers.location], [302, "/there"]);
    assert.equal((await visit("/missing")).status, 404);
    assert.deepEqual((await visit("/customer/login")).headers["set-cookie"], ["a=1", "b=2"]);
    assert.equal((await visit("/style.css")).headers["content-type"], "text/css");
    assert.equal(asked.length, 6);
});

test("Go does not show the page of one customer to another", { skip: VERSION !== "go" && "only Go is in front of Magento" }, async () => {
    const port = PORT + 3;
    const anna = await visit("/sales/order/history", { port, headers: { Cookie: "PHPSESSID=1; name=Anna" } });
    assert.match(anna.text, /for Anna/);
    assert.match((await visit("/sales/order/history", { port, headers: { Cookie: "PHPSESSID=2; name=Bob" } })).text, /for Bob/);
    assert.match((await visit("/sales/order/history", { port })).text, /for nobody/);
    // the page of a guest without a session is kept
    asked = [];
    await visit("/guest.html", { port });
    await visit("/guest.html", { port });
    assert.equal(asked.length, 1);
});
