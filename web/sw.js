// 缩略图缓存（Service Worker）。
// 列目录给的缩略图地址 /thumb/{id}?exp=..&sig=.. 每 6 小时换一次过期时间，浏览器按地址缓存，换了地址就全部重下；
// 云盘在家里电脑上，往外送数据只有几 Mbps，一屏缩略图要等好几秒。同一个文件的缩略图永远不变，
// 所以这里按「文件 ID + 大小」存进 Cache Storage，看过的以后都不用再下。只管 /thumb/，别的请求一概不碰。
const CACHE = "xiaoju-thumbs-v1";
const MAX_ENTRIES = 20000; // 约 300MB；超过就删掉最早存的一批

self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (event) => event.waitUntil(self.clients.claim()));

const thumbKey = (url) => {
  const m = url.pathname.match(/\/thumb\/([0-9a-f-]{36})$/i);
  if (!m) return null;
  const size = url.searchParams.get("size");
  return `${url.origin}/thumb/${m[1].toLowerCase()}${size ? `?size=${encodeURIComponent(size)}` : ""}`;
};

self.addEventListener("fetch", (event) => {
  const req = event.request;
  if (req.method !== "GET") return;
  let url;
  try { url = new URL(req.url); } catch { return; }
  const key = thumbKey(url);
  if (!key) return;
  event.respondWith(thumb(req, key, event));
});

async function thumb(req, key, event) {
  const cache = await caches.open(CACHE);
  const hit = await cache.match(key);
  if (hit) return hit;
  let res;
  try {
    // 用 cors 取才看得到状态码（服务端 /thumb 带了跨域头）；只存成功的，404（还没做好）下次照样再问
    res = await fetch(req.url, { mode: "cors", credentials: "omit" });
  } catch {
    return fetch(req); // 跨域不通（老服务端）：照原样取，不缓存
  }
  if (res.ok) {
    const copy = res.clone();
    event.waitUntil(cache.put(key, copy).then(() => trim(cache)).catch(() => {}));
  }
  return res;
}

let puts = 0;
async function trim(cache) {
  if (++puts % 200) return;
  const keys = await cache.keys();
  if (keys.length <= MAX_ENTRIES) return;
  for (const k of keys.slice(0, keys.length - MAX_ENTRIES + 2000)) await cache.delete(k);
}
