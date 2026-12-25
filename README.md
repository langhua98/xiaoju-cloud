# xiaoju-cloud

以 **Telegram 私有频道** 作为存储后端的自托管云盘（MVP 阶段）。

- 文件按固定大小切块，每块经 **AES-256-CTR 加密**后作为一条文档消息存进私有频道；
- 目录树、文件名、分块与消息的映射全部存在 **PostgreSQL**，频道里只能看到加密后的 `<uuid>.partNNNN`；
- 走 **MTProto**（[gotd/td](https://github.com/gotd/td)），单块最大 2GB，可按偏移读取，支持 HTTP Range（断点续传、视频拖动）；
- 存储驱动可插拔：`telegram`（生产）/ `local`（本地开发，无需 Telegram）。

## 架构

```
客户端 ──HTTP──▶ api ──▶ service ──▶ storage.Driver ──▶ Telegram 私有频道 / 本地磁盘
                          │  (切块 + 加密 + Range 解密)
                          └──▶ meta ──▶ PostgreSQL（目录树、分块映射、包裹后的文件密钥）
```

| 目录 | 说明 |
|---|---|
| `cmd/xiaoju` | 入口：`xiaoju serve` / `xiaoju migrate [up\|down]` |
| `migrations/` | SQL 迁移脚本（内嵌进二进制，`serve` 启动时自动执行） |
| `internal/config` | 环境变量配置 |
| `internal/db` | 连接池与迁移执行器 |
| `internal/meta` | 元数据仓储（users / files / file_parts） |
| `internal/crypto` | 文件密钥包裹（AES-GCM）与可从任意偏移解密的 AES-CTR |
| `internal/service` | 上传切块加密、可 Seek 的解密读取器、删除 |
| `internal/storage` | 存储驱动接口；`telegram/` MTProto 驱动，`local/` 本地驱动 |
| `internal/api` | HTTP API |
| `web/` | 网页前端（纯静态，部署到 GitHub Pages） |

### 加密

- 每个文件随机生成 32 字节 DEK，用主密钥 `XIAOJU_MASTER_KEY` 以 AES-GCM 包裹后存进 `files.dek_wrapped`；
- 每个分块使用独立随机 IV 的 AES-256-CTR，因此可以从任意字节偏移解密，Range 请求只需下载需要的部分。
- **主密钥丢失 = 所有文件无法解密**，请单独、安全地备份。

### Telegram 驱动要点

- 上传：`upload.saveBigFilePart`（512KB 分片，4 并发）→ `messages.sendMedia` 发到频道，记录 `message_id`；
- 下载：`channels.getMessages` 拿到文档位置（缓存 30 分钟），`upload.getFile` 按 1MB 对齐读取；`FILE_REFERENCE_EXPIRED` 时自动刷新重试；
  一个读取流同时下载后面最多 4 块（滑动窗口，从 1 块开始、读得越多同时下得越多：看视频、下载大文件快，缩略图、视频探测这种
  只读一小段的不会多下）——思路来自 Teldrive 1.x（见文末“参考”）；
- `FLOOD_WAIT_X`：中间件自动等待并重试（最多 3 次，单次最长 1 分钟）；发消息、取消息、删消息这类请求还会主动排匀
  （平均 100ms 一个，最多连着 5 个，Teldrive 的默认值），对账扫描、批量删除时不容易被限流；上传、下载文件分片的请求不限；
- 可选：多个 Bot 轮流上传、下载（见下面“多个 Bot 轮流用”）；
- 连接方式 `TG_TRANSPORT`：`tcp` 直连数据中心 IP（不依赖 DNS，Hugging Face Spaces 上只能用这个），或 `websocket` 经 `*.web.telegram.org:443`；启动 90 秒内连不上会报错退出；
- 每条消息的说明里写入 `{"f": 文件ID, "p": 分块号, "sha256": ...}`，作为数据库丢失时的兜底线索。

## 快速开始

### 1. 准备 Telegram

1. 在 <https://my.telegram.org> 申请 `api_id` / `api_hash`；
2. 用 [@BotFather](https://t.me/BotFather) 创建 Bot，拿到 token；
3. 新建一个**私有频道**，把 Bot 加为管理员（需要“发布消息”“删除消息”权限）；
4. 获取频道 ID（如把频道消息转发给 @userinfobot，形如 `-100xxxxxxxxxx`）。

> 中国大陆网络无法直连 Telegram，服务需部署在海外或配置可用网络。

### 2. 运行

```bash
cp .env.example .env            # 填写配置；XIAOJU_MASTER_KEY 用 openssl rand -hex 32 生成
docker compose up -d --build    # 启动 PostgreSQL + xiaoju
```

没有服务器？见 [部署到 Hugging Face Spaces](docs/deploy-huggingface.md)。
家里有一台常开的 Windows 电脑？见 [搬到家里的 Windows 电脑](deploy/windows/README.md)（PostgreSQL 也在本机，用隧道开到公网）。

或本地开发（Go 1.25+）：

```bash
make db                          # 只启动 PostgreSQL
# .env 中设置 XIAOJU_STORAGE=local 即可不依赖 Telegram
make run
```

## API

所有 `/api/*` 请求需带 `Authorization: Bearer $XIAOJU_ADMIN_TOKEN`，或 `X-Xiaoju-Token: $XIAOJU_ADMIN_TOKEN`（Authorization 头被占用时，如私有 HF Space）。

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/folders` | 新建目录，body：`{"name": "..", "parent_id": null}` |
| `GET` | `/api/folders/{id\|root}/children` | 列出目录内容（文件夹在前按名字；文件按拍摄时间、没有时按上传时间，新的在前）；照片、视频带 `thumb`（签名的缩略图地址）、`duration`（视频秒数）和 `taken_at`（拍摄时间），后两个生成过缩略图后才有；文件夹带 `counts`（里面连同子文件夹有几张照片、几个视频、几个其他文件）、`cover`（封面：最新一张照片 / 视频的缩略图地址）和 `private` |
| `POST` | `/api/files?name=..&parent_id=..[&dedupe=1]` | 上传，请求体为文件原始内容（流式）；`dedupe=1` 时网盘里已有内容完全一样（整个文件 SHA-256 相同）的文件就不再存，返回 `200 {"same_content":true,"file":那个文件}` |
| `POST` | `/api/files/known` | `{"sha256":["十六进制",…],"parent_id":..}`：这些内容网盘里已经有了吗，回答 `{"known":{"十六进制":文件}}`（不在回收站里的；传进私密文件夹时只认私密文件夹里的那份）。网页上传照片前先问 |
| `POST` | `/api/uploads` | 断点续传开始：`{"name","parent_id","size","mime","probe","dedupe"}` → `201 {"id","offset":0,"chunk"}`；同一个文件夹里有同名、同大小、`probe`（开头结尾各 1MB 的 SHA-256）也一样的没传完的，返回 `200` 和它的进度 |
| `PUT` | `/api/uploads/{id}?offset=N` | 传一段（请求体是文件里从 N 开始的字节，建议 `chunk` 那么多）→ `{"offset"}`；传完 `201 {"file"}`；N 和服务端收到的对不上 `409 {"offset":实际收到的}` |
| `GET` | `/api/uploads/{id}` | 断点续传的进度 `{"offset","size"}`；传完了或被清理了 404 |
| `GET` | `/api/files/{id}` | 文件元数据 |
| `GET` | `/api/files/{id}/content[?inline=1]` | 下载，支持 `Range` |
| `POST` | `/api/files/{id}/link` | 生成 6 小时有效的签名下载链接 `/dl/{id}?exp=..&sig=..`（无需认证头，可加 `&inline=1` 在线预览）；照片另给 `preview`：大图预览 `/pv/{id}?..`（最长边 1600 的 JPEG）；配置了视频中转时视频另给 `stream`（见「视频中转」） |
| `GET` | `/api/search?q=&folder=&private=1&cursor=&limit=` | 全盘搜文件和文件夹（不分大小写，不含回收站）：搜索词按空格分开，每个词都要出现在名字、自动标签或拍摄年月（“2025年10月”）里；`{"items":[{文件,"path","thumb","tags":[{"name","kind"}]}],"next_cursor"}`；私密文件夹里的带 `private=1` 才搜；带 `folder=` 只在那个文件夹里找 |
| `GET` | `/api/tags` | 所有自动标签和数量、封面（不含私密文件夹里的），地点只列到城市那一级 |
| `GET` | `/api/library?tag=&year=&nogeo=1&cell=&cells=&limit=&offset=` | 整个网盘里有某个标签的、某一年的、没有拍摄坐标的、或者地图上某一叠里的文件，拍摄时间新的在前；`{"items","total","next"}` |
| `GET` | `/api/map?cell=&year=&south=&west=&north=&east=` | 按拍摄坐标把照片聚成一叠一叠（App 的地图）：`{"clusters":[{"lat","lon","count","name","cover","cells"}],…}`，`cell`、`cells` 原样传给 `/api/library` 就是这一叠里的照片 |
| `GET` | `/api/folders/{id}/timeline` | 每个月有几张照片、从 `/children` 的第几个开始（App 按月跳转） |
| `GET` | `/api/files/{id}/info` | 自动标签、所在文件夹的路径（App 看大图的信息卡） |
| `GET` | `/api/duplicates` | 内容完全一样的文件，按 SHA-256 分组：`{"groups":[{"sha256","size","files":[{文件,"path","in_private","thumb"}]}],"extra_bytes"}`（回收站里的不算） |
| `POST` | `/api/shares` | 分享链接：`{"file_id","expires_days"（0 不过期）,"password"}` → `{"id","token","expires_at","has_password"}`；网页地址是 `share.html#token` |
| `GET` / `DELETE` | `/api/shares`、`/api/shares/{id}` | 列出、撤销分享链接 |
| `GET` | `/api/s/{token}[?folder=id]` | 不需要认证（按 IP 限速）：分享的文件，或文件夹（及子文件夹）里的条目，文件带签名的 `url`、`preview`；设了密码的要带 `X-Share-Key`；没有 / 撤销了 404，过期 410 |
| `POST` | `/api/s/{token}/unlock` | `{"password"}` → `{"key"}`（12 小时有效）；密码不对 403；每个 IP 每分钟最多 10 次 |
| `POST` | `/api/drops` | AI 上传链接：`{"name"（备注）,"folder_id"（不填是根目录“AI 上传”）,"expires_days"（0 不过期）}` → `{"id","token","path":"/u/<token>",…}` |
| `GET` / `DELETE` | `/api/drops`、`/api/drops/{id}` | 列出（带传过几个、多少字节）、撤销上传链接 |
| `GET` | `/u/{token}` | 不需要认证（按 IP 限速）：浏览器打开是上传页面；`Accept: application/json` 或 `?format=json` 是 JSON 说明，curl 是纯文字说明。只能上传，不能列目录、下载、删除；没有 / 撤销了 404，过期 410 |
| `PUT` / `POST` | `/u/{token}/{文件名}`、`/u/{token}` | 不需要认证：`curl -T 文件 https://…/u/<token>/`；`curl -F file=@a -F file=@b https://…/u/<token>`（multipart，可以多个）；或原始请求体 + `?name=` → `201 {"files":[{"name","size","mime","sha256"}]}`。同名改名“名字 (2)”，不覆盖 |
| `GET` | `/api/maintenance/activity` | 正在进行的上传数、多久没有上传了（部署前用，见“线上部署”） |
| `PATCH` | `/api/files/{id}` | 只放要改的：`{"name"}` 重命名、`{"parent_id"}` 移动（`null` 是根目录）、`{"private": true}` 文件夹设为私密；重名 409，文件夹移进自己里面 / 文件设私密 400 |
| `DELETE` | `/api/files/{id}[?permanent=1]` | 移入回收站；`permanent=1` 永久删除文件（只从目录里拿掉，频道消息不删，见下面「已永久删除的」）；文件夹要先在回收站里，连同里面的文件一起删 |
| `GET` | `/api/purged?limit=&cursor=` | 已永久删除的文件（频道里的数据还在），最近删的在前 |
| `POST` | `/api/purged/{id}/restore` | 找回：放回原来的文件夹（不在了放根目录），重名加「(恢复)」 |
| `DELETE` | `/api/purged/{id}` | 彻底删除：销毁文件密钥，频道里留下的分块再也解不开，不能再找回（48 小时以内上传的分块顺手从频道删掉）→ 204 |
| `DELETE` | `/api/purged` | 全部彻底删除 → `{"shredded": n}` |
| `POST` | `/api/files/{id}/restore` | 从回收站放回原处（原来的文件夹也删了时放回根目录；原处有同名的 409） |
| `GET` | `/api/trash` | 回收站：单独删掉的条目，最近删的在前 |
| `GET` | `/api/stats[?folder=id]` | 整个网盘（或一个文件夹里，连同子文件夹）的文件数、照片 / 视频 / 其他、大小、已双备份的文件数 |
| `GET` | `/api/backup/phone` | 手机备份到哪了：“相册”“隐藏相册”各有几个文件、最近一次上传，以及快捷指令最近一次清单（手机上几个、当时已有几个、之后又传了几个） |
| `POST` | `/api/ingest/uploads` | App 的断点续传：头部同 `/api/ingest`，加 `X-File-Size`、`X-Upload-Probe`；传过的返回 `{"result":"skipped"}`，否则返回 `{id,offset,chunk}`，之后 `PUT /api/ingest/uploads/{id}?offset=` 一段段传、`GET /api/ingest/uploads/{id}` 查进度（不需要认证） |
| `GET` | `/api/ingest/exists` | 批量上传前先问：头部 `X-File-Name`、`X-File-Size`（字节数）、`X-Xiaoju-Album`（以及 App 用的 `X-Xiaoju-Album-Name`），返回 `{"result":"exists"\|"missing"}`（不需要认证） |
| `POST` | `/api/ingest/plan` | JSON `{"album","names","sizes"}`（各一行一个文件，名字不带扩展名，大小是“30.4 MB”这样的文字；从相册直接读时用 `dates` 代替 `sizes`）：回答 `{"todo":"3\n7","count":2,"uploaded":120,"files":122}`，todo 是还没传过的是第几个；每次清单记进 `ingest_checks`（不需要认证） |
| `GET` | `/api/ingest/names` | 头部 `X-Xiaoju-Album`：相册里每个文件 `SHA-256("名字\|字节数")`（`text/plain`，一行一个；带“ (2)”序号的另给去掉序号的一行；只给摘要，列不出文件名；不需要认证） |
| `GET` | `/thumb/{id}?exp=..&sig=..` | 320×320 的 JPEG 缩略图（地址来自列目录，无需认证头；做不了的返回 404） |

开启了 Face ID / 指纹或格子口令后，上面这些文件接口需要 `X-Xiaoju-Session` 会话（见下方「刷脸登录」「格子口令」）。

```bash
T="Authorization: Bearer change-me"
curl -H "$T" --data-binary @movie.mp4 "http://localhost:8080/api/files?name=movie.mp4"
curl -H "$T" -H "Range: bytes=0-1048575" "http://localhost:8080/api/files/<id>/content" -o head.bin
```

## 网页前端

`web/` 是纯静态页面（相册卡片、照片墙、大图查看、多选、回收站、私密相册、拖拽上传），推送到 `main` 后由
`.github/workflows/pages.yml` 发布到 GitHub Pages：`https://<用户名>.github.io/xiaoju-cloud/`。

1. 仓库 **Settings → Pages → Build and deployment → Source** 选 **GitHub Actions**；
2. 服务端设置 `XIAOJU_CORS_ORIGINS=https://<用户名>.github.io`（允许该网页跨域调用 API）；
3. 可选：仓库变量 `XIAOJU_API_URL` 设为服务端地址，网页会默认填好；
4. 打开网页，输入 `XIAOJU_ADMIN_TOKEN` 登录（服务端地址取自 `config.js`，为空时才需要填写）。令牌只保存在当前页面内存中；
   登录后的会话（12 小时）保存在当前标签页，刷新页面不用重新登录，关闭标签页即失效。

部署在 HF Space 时 Space 需要是公开的，见 [部署文档](docs/deploy-huggingface.md#网页前端)。

**界面**（2026-10-19 重新设计，照片优先）：
- 顶栏只有 Logo、备份状态小圆点（绿色已双备份、橙色备份中、红色异常，点开是“备份状态”）和头像菜单
  （备份状态、回收站、登录安全、快捷指令批量备份、退出登录），毛玻璃效果，滚动时浮在内容上。深色为主，橙色只用在主要按钮和选中状态，
  图标是 `app.js` 里 `ICONS` 一套线条图标（HTML 里写 `data-icon="名字"`）。
- 根目录：文件夹是带封面的相册卡片（封面是里面最新一张的缩略图，下面写“361 张照片 · 148 个视频”），散落的文件在下面“其他文件”。
  进了文件夹：大标题 + 一行统计（只算这个文件夹的），子文件夹也是卡片，照片按拍摄日期分组（今天、昨天、10月18日 周六；
  照片稀疏时按月），超过 60 个时右边有时间滑条，按住拖动快速跳到某个月。
- 右下角 ＋：上传照片和视频（传进当前文件夹，根目录时进“相册”；文件名和大小相同的跳过，同名不同内容改名“名字 (2)”；
  **名字不同但内容一样的也跳过**：浏览器先算每个文件的 SHA-256（64MB 以下用 `crypto.subtle`，更大的用 `app.js` 里能分段算的
  `Sha256`，每次读 4MB），20 个一批问 `/api/files/known`，算完第一批就开始传，后面边传边算；网盘里改过名、挪到别的文件夹的照片都认得出来）、
  上传文件、新建文件夹、快捷指令。
- 长按（或点“选择”）进入多选：底部“下载 / 移动 / 删除”。删除是移入回收站，提示里可以撤销；回收站在头像菜单里，可以恢复或永久删除。
  **选得快**（`app.js` 的 `bindItem`、`dragArm`）：多选时手指横着一划，划过的都选上（从已选的开始划是一起取消），不松手上下移动接着选一整片，
  贴近屏幕上下边自动滚动；竖着划照样滚动。长按住不放直接拖也一样。网格的日期标题右边“选择”选一整天。电脑上按住鼠标拖、Shift 点选一段、
  Ctrl/⌘+A 全选、Delete 删除、Esc 退出。删除、撤销每次 4 个请求一起发，几百张也很快。回收站里点一行勾选，选中的一起恢复或永久删除。
  每行不再有删除按钮。文件夹右上角 ⋯：重命名、设为 / 取消私密、移动、删除。
- **私密相册**（`files.private`，隐藏相册、私密相册默认私密）：封面和里面的缩略图默认模糊，点“解锁查看”验证——注册了刷脸设备用
  Face ID / 指纹，否则开了格子口令就答一道题，都没开就点一下。切到别的 App、锁屏后重新遮住（`visibilitychange`）。只是防旁人瞄到：
  原图本来就要登录（和格子口令抽查）才能看。取消私密也要先解锁。
- **备份状态**：两个 Telegram 账号的双备份进度、定期检查的进度，以及手机上的照片备份到哪了（`/api/backup/phone`：快捷指令每次运行报的清单）。
- **大图预览**：照片先显示服务端缩小的 1600px JPEG（`/pv/`，`service/previews.go`：当场从原图生成，只缓存在内存里约 96MB，
  不写磁盘也不进数据库），比原图小得多，HEIC 在电脑的 Chrome 里也能看；放大到 1.6 倍以上自动换成原图。
- **实况照片**：同一个文件夹里同名的一张照片和一段 4 秒以内的 MOV 合成一个，网格里标“实况”，大图左上角点“实况”在照片上播放；
  选中、移动、删除、下载时两个一起（`pairLivePhotos`、`withLive`）。统计里的视频数仍然算上了这些 MOV。
- **重复文件**（头像菜单）：内容完全一样的文件一组一组列出来，默认留私密文件夹里的那份（没有就留最早传的），点一下换；
  “删掉多余的”移进回收站，可以撤销。
- **分享链接**：文件夹 ⋯、大图右上角、多选（只选一项时）里“分享”，选有效期（1 / 7 / 30 天、永久）和可选的密码，生成
  `share.html#<随机串>`；头像菜单的“分享的链接”里复制、撤销。打开的人不用登录：`web/share.html` + `share.js` 是单独的页面，
  能进子文件夹、看大图（预览）、放视频、下载。私密相册里的也能分享（分享时会提醒）。
- **AI 助手**（头像菜单，有待批准的申请时头像上有红点）：发 AI 令牌、批准危险操作、看操作记录和撤销，见下面「AI agent 接口」。
- **AI 上传链接**（「AI 助手」里的“上传链接”，`api/drops.go`；迁移 `0016_agents` 起和 AI 令牌存在同一张 `agent_tokens` 表）：生成一个链接 `https://<服务端>/u/<随机串>` 发给 AI agent，
  打开就是上传页面（服务端自己出的页面，不依赖 GitHub Pages），agent 用 curl 直接传，链接里写着用法；“复制给 AI 的说明”复制一段可以直接粘贴给 agent 的话。
  只能往一个文件夹里传（默认根目录的“AI 上传”，也可以选当前文件夹），可以设有效期，随时撤销；列表里能看到每个链接传过多少。
- **添加到主屏幕**（`manifest.webmanifest`、`icons/`）：Safari 分享 → 添加到主屏幕，像 App 一样全屏打开。头像菜单里有说明。
- 回收站里的东西放满 30 天自动永久删除（`PurgeExpiredTrash`，每小时看一次）。
- **永久删除不删 Telegram 里的数据**：只从目录里拿掉，记录（含包裹后的文件密钥）和分块位置挪进 `purged_files`，
  网页「回收站 → 已永久删除的…」里能找回。一是要删掉以后还能找回来；二是 Telegram 只让 Bot 删 48 小时以内的消息
  （`MESSAGE_DELETE_FORBIDDEN`，管理员 Bot 也一样），放满 30 天再删本来就删不掉。对账删残块时也不会动这些分块。
- **彻底删除（加密粉碎）**：「已永久删除的」里点「彻底删除」（网页和 App 都有），把 `purged_files` 那一行连同包裹好的文件密钥删掉。
  每个文件的分块是用它自己的随机密钥加密的，密钥没了，频道里留下的分块就是谁也解不开的密文，所以不用真的删消息
  （`internal/service/shred.go`；48 小时以内上传的分块顺手删掉）。旧的数据库备份里还有这把密钥（用主密钥包着），
  要让它们也作废就**更换主密钥**，见下面。
- **更换主密钥**：`XIAOJU_MASTER_KEY` 填新的、`XIAOJU_PREVIOUS_MASTER_KEY` 填旧的，重启。启动时在一个事务里把文件密钥、
  已永久删除的文件的密钥、缩略图、谷歌授权令牌、格子口令全改用新主密钥（`internal/rekey`，出错就不启动、一处也不改；
  可以重复运行），然后马上做一次新的数据库备份。确认起来了就删掉 `XIAOJU_PREVIOUS_MASTER_KEY`、旧主密钥也别留。
  之前的数据库备份（频道置顶的、网盘里的、本机 pg_dump）从此解不开。Windows 上用 `deploy/windows/rotate-key.ps1` 一步做完；
  GitHub Secrets 里的 `XIAOJU_MASTER_KEY` 也要改，中转站（Hugging Face）用的是同一把。

上传 2 个并发，网络中断或服务端出错（多为 Telegram 限流）时自动重试 3 次。
**16MB 以上的文件断点续传**（`/api/uploads`，`internal/service/resumable.go`）：每段 8MB 一个请求，服务端收到的数据加密后攒在临时文件里，
攒满一个分块就写进 Telegram，同时把进度和整个文件 SHA-256 的中间状态记进 `upload_sessions`。网络断了、页面进了后台：
等几秒问服务端收到了多少，从那里接着传（最多连着失败 30 次才算失败）；服务端重启（部署）了：从最后一个写进 Telegram 的分块接着传；
刷新页面后重新选同一个文件：按名字、大小、开头结尾 1MB 的摘要认出来接着传。旧请求挂住时（手机断网，服务端还在等数据）新请求直接接手；
30 秒收不到数据就不等了。24 小时没动静的会被清理（分块一起删）。服务端还没有这个接口时退回一个请求传完。
上传期间屏幕保持常亮（支持屏幕唤醒锁的浏览器），显示预计剩余时间，传完可以“继续选下一批”。

> iPhone 上一次选几百张时，点“添加”后系统要先把每张照片准备好（必要时转换格式、从 iCloud 下载原图）才交给网页，
> 网页拿不到进度，只能显示已经等了多久。一次选 100 张左右最顺；几百上千张请用下面的「快捷指令批量上传」。

**照片墙**：照片、视频占多数的文件夹（比如“相册”）自动用网格显示缩略图（手机上一行 3 张、铺满屏宽，视频右下角标时长），
其他文件夹用列表（照片也带小缩略图）；右上角可以切换，按文件夹记住。
文件按**拍摄时间**排、新的在前（文件夹排最前、按名字）：照片读 EXIF 的 DateTimeOriginal（JPEG、PNG、HEIC，自己解析，
没写时区时按 `XIAOJU_TIMEZONE` 算），视频读 iPhone 写的 `com.apple.quicktime.creationdate`，没有时读 `creation_time`；
都在生成缩略图时一起读，存在 `files.taken_at`。读不到的（截图、下载来的图）按上传时间排。

**大图查看**：点开一张后左右滑动切换（电脑上用 ← → 或两侧箭头），双指或双击放大、放大后拖动查看，往下拖关闭，
单击隐藏顶栏；顶栏可以下载、删除（移入回收站，可以撤销）。手机的返回手势也是关闭，不会退出相册。
视频不用浏览器自带的控件（iPhone 上它会接管视频上的手势，左右滑不动，没点播放前也什么都不显示），
用自己画的播放键和底部控件（播放 / 暂停、进度、时间、静音、全屏），视频上照样能左右滑。iPhone 不允许没点过就带声音自动播放，
所以停在播放键上等点；这台设备解不了的编码（比如有的 HEVC）显示原因和错误编号，可以下载后用相册打开。
只有停在某一张上才加载原图（计入格子口令的“看了几张”，同一张来回看只算一次），旁边几张只用缩略图垫着。

**缩略图**：服务端生成 320×320、居中裁剪的 JPEG。照片用 libvips（认得 iPhone 的 HEIC，按拍摄方向转正），视频用 ffmpeg
截第一帧，并且只从 Telegram 拉取视频的索引和第一帧，不下载整个视频。上传完在后台生成，没生成过的第一次显示时现做（最多同时 3 张）。
App 和网页按文件 ID 把缩略图存在手机 / 浏览器里（App：`Caches/thumbs`，最多约 600MB；网页：`web/sw.js` 放进 Cache Storage），
地址里的过期时间每 6 小时变一次也不用重下；自己点「退出登录」时清掉。
缩略图用主密钥加密后存在**数据库**里（每张约 10–20 KB，一万张约 150 MB，注意免费数据库的容量），不占 Telegram 的发送频率；
永久删除文件时一起删掉。缩略图很小，**不计入**格子口令的抽查；签名和下载链接分开，不能用来下载原图。
Docker 镜像里装了 `vips-tools vips-heif ffmpeg`（`xiaoju thumb 输入 输出.jpg` 可以检查）；没装时不生成，网页显示图标。

**自动更新**：发布时工作流给网页打上提交号（`version.json`、资源地址的 `?v=`）。已经打开的旧页面在启动和切回前台时检查版本：
没登录时自动换成新版；已登录时顶部提示“网页有新版本”（令牌和会话只在内存里，刷新后要重新登录）。

本地预览：`python3 -m http.server -d web 8090`，服务端设置 `XIAOJU_CORS_ORIGINS=http://localhost:8090`。

## 自动标签

上传后按**文件自带的信息**自动打标签，全盘搜索（网页、AI 的 `/search` 和 MCP `search_files`）同时搜名字和标签，
结果里列出标签、和搜索词对上的标出来。**不识别图片内容**（2026-12 选定），照片不交给任何 AI 或外部服务。

| 种类 | 例子 | 从哪来 |
|---|---|---|
| 类型 `type` | 照片、截图、视频、录屏、音频、PDF、文档、表格、演示文稿、压缩包、安装包 | 文件类型、扩展名；截图看 iPhone 写的 EXIF UserComment 和文件名 |
| 拍摄地 `place` | 日本、京都府、京都 | 照片 EXIF / 视频元数据里的 GPS，用内置的离线地名表换成地名（`internal/places`），不联网 |
| 设备 `device` | iPhone 15 Pro、SONY、自拍 | EXIF 的相机型号、厂商、镜头（前置镜头 = 自拍），视频的 com.apple.quicktime.model |
| 来源 `source` | 微信 | 文件名（mmexport、wx_camera） |

拍摄年月不存成标签，搜索时直接按 `taken_at`（没有时按上传时间、`XIAOJU_TIMEZONE` 时区）比，搜“2025年10月”“2024年”都行；
英文和常见说法有别名（photo → 照片、wechat → 微信，见 `internal/tags`）。

- 照片、视频在生成缩略图时顺便打（这时已经读了元数据）；其他文件上传完当场打。表 `file_tags`，迁移 `0021_tags`。
- 老文件：服务启动后先补缩略图，再由 `BackfillTags` 补标签（`files.tags_version` 小于 `tags.Version` 的）：照片只读 EXIF 那一小段，
  视频让 ffmpeg 只读索引，不重新生成缩略图；一个接一个地做，读失败的下次启动再试。改了规则把 `tags.Version` 加一就会重打。
- 地名表 `internal/places/places.tsv.gz`（约 550 KB）来自 [GeoNames](https://www.geonames.org)（CC BY 4.0）人口 1.5 万以上的约 3.4 万个城市，
  有简体中文名的用中文；离最近的城市 30 km 以内才认城市，150 km 以内只认国家和省。重新生成见 `internal/places/gen/main.go`。
- 还没做：手动加、删标签，按标签浏览的页面。

## AI agent 接口（REST + MCP）

让 AI（Claude、ChatGPT、自己写的脚本）管理网盘：找文件、看缩略图、下载、上传、建文件夹、改名、移动、移进回收站、分享。
代码在 `internal/api/agent*.go`、`mcp.go`，数据层 `internal/meta/agents.go`，迁移 `0016_agents`，测试 `TestAgentAPI`。

**令牌**：网页「AI 助手」→ 新建令牌（当场刷脸 + 格子题），只显示一次。`xa_` 开头，库里只存 SHA-256。
请求头 `Authorization: Bearer xa_…`（或 `X-Xiaoju-Agent`）。换管理员令牌（`XIAOJU_ADMIN_TOKEN`）后所有 AI 令牌一起失效。
默认永久有效（也可以选 1 / 7 / 30 / 90 天，网页上能「设为永久」，`PATCH /api/agents/{id} {"never_expires": true}`）；不用了在网页上撤销。
AI 拿到的下载链接（`POST /items/{id}/link`）也不过期，令牌被撤销、过期、冻结或去掉下载权限时链接跟着失效。
视频另外多给一个 `stream`（和 `stream_expires_at`，6 小时有效）：配了视频中转并且中转在线时才有，走 Hugging Face 直接从 Telegram 取，不经过家里电脑的上传带宽（见 [视频中转](deploy/windows/README.md#视频中转看视频快)）。

| 预设 | 权限 |
|---|---|
| 只读 `readonly` | `files:read`（列目录、搜索、统计、找重复、缩略图）、`ops:read`（备份状态） |
| 只读 + 下载 + 上传 `upload` | `files:read`、`files:download`、`files:upload` |
| 整理 `organize` | 再加 `files:organize`：建文件夹、改名、移动、移进回收站、放回、批量 |
| 全部 `admin` | 再加 `shares:manage`（分享链接，不填有效期是 7 天，`expires_days: 0` 是永久）、`ops:read`（备份状态）、`danger:request`（申请危险操作） |

网页上也可以不用预设，直接勾选要给的权限（比如只读 + 申请危险操作）；接口是 `POST /api/agents {"scopes": [...]}`。

**护栏**：
- 可以限定在一个文件夹里（之外的一律 404）；私密文件夹默认看不到、搜不到，发令牌时勾选才行。
- 删除只进回收站。永久删除、清空回收站、取消私密、清理残块只能 `POST /requests` 申请，你在网页上批准（刷脸 + 格子题）才执行，24 小时不批自动作废。
- 不限速；请求数、上传、下载、照片视频原图、新建分享默认不限量（用量照样记，`/me` 能看到）。其他每天额度（可按令牌改，0 表示不限）：移进回收站 500 个。
  连续被拒 50 次自动冻结，网页上解冻。
- 一次改动超过 50 个文件要先 `dry_run` 预演拿 `plan_id`（10 分钟内有效，文件中间被改过就作废）。
- 改名、移动可以带 `If-Match: <etag>`，文件被别人改过返回 412；上传可以带 `Idempotency-Key`，重试不会传两份。
- 每个请求（包括被拒绝的）都记进 `agent_audit`。网页「操作记录」里改名、移动、移进回收站、放回、上传、新建文件夹都能撤销（批量的可以整批撤），
  之后又被改过的不动。审计日志留 180 天。

**REST**（`/api/agent/v1`，错误统一是 `{"error","code","hint"}`）：

| 方法 | 路径 | 说明 |
|---|---|---|
| `GET` | `/me` | 这把令牌能做什么、范围、今天的额度 |
| `GET` | `/items?path=/a/b`、`/items/{id}` | 条目信息；文件夹带 `children`（`?limit=&cursor=` 分页） |
| `GET` | `/search?q=&type=&mime=&taken_from=&taken_to=&in=` | 在范围内递归搜索（`in` 是起点路径） |
| `GET` | `/stats?path=`、`/duplicates`、`/trash` | 统计、重复文件、回收站 |
| `GET` | `/items/{id}/thumb`、`/preview`、`/content`（支持 Range）；`POST /items/{id}/link`（下载链接，不过期，令牌撤销就失效） | 看和下载 |
| `POST` | `/folders` `{"path"}` | 像 `mkdir -p` |
| `PUT` | `/files?path=/a/b/名字.ext` | 请求体是文件；缺的文件夹自动建，重名自动改名“名字 (2)” |
| `POST` | `/uploads` → `PUT /uploads/{id}?offset=`、`GET /uploads/{id}` | 大文件断点续传 |
| `PATCH` | `/items/{id}` `{"name"}` / `{"to":"/目标"}` / `{"parent_id"}` | 改名、移动 |
| `DELETE` | `/items/{id}`；`POST /items/{id}/restore` | 移进回收站、放回 |
| `POST` | `/batch` `{"ops":[{"op":"move","id","to"},…],"dry_run":true}`，再 `{"plan_id"}` | 批量（最多 500 条） |
| `GET` / `POST` / `PATCH` / `DELETE` | `/shares`、`/shares/{id}` | 这把令牌建的分享；`PATCH {"expires_days"}` 改有效期（0 是永久，链接不变） |
| `POST` / `GET` | `/requests`、`/requests/{id}` | 申请危险操作 `{"action":"purge","ids":[…],"reason"}`、查结果 |
| `GET` | `/audit`、`/ops/backup`、`/ops/activity` | 自己的操作记录、备份状态 |
| `GET` | `/busy` | 人是不是正在用云盘传东西（看视频、下载、手机备份）：`{"busy", "user_transfers", "idle_seconds"}`。监控录像这类后台上传在 busy 时先存在本机，等空闲再传 |

**MCP**（Streamable HTTP，`POST /mcp`，同一个令牌）：工具和上面一一对应（`list_folder`、`search_files`、`view_thumbnail`、`read_file`、
`upload_file`、`move`、`move_to_trash`、`batch_changes`、`request_dangerous_action`…），只列出令牌有权限的。

```bash
claude mcp add --transport http xiaoju https://<服务端>/mcp --header "Authorization: Bearer xa_…"
```

**网页用的管理接口**（要登录会话）：`POST/GET /api/agents`、`PATCH/DELETE /api/agents/{id}`、`POST /api/agents/revoke-all`、
`GET /api/agents/audit[?quiet=1]`、`POST /api/agents/audit/{id}/undo`、`POST /api/agents/batches/{id}/undo`、
`GET /api/agents/requests`、`POST /api/agents/requests/{id}/approve|reject`。

## 测试

```bash
make test               # 单元测试
make test-integration   # 含 PostgreSQL 集成测试（需要 make db）
```

## 双备份

只用一个 Telegram 账号时，账号或频道出问题数据就全丢了。可以用**另一个账号**再建一个备份 Bot 和私有频道：

1. 用第二个账号找 @BotFather 创建备份 Bot，新建私有频道并把该 Bot 设为管理员（发布、删除消息权限）；
2. 设置 `TG_BACKUP_BOT_TOKEN` 与 `TG_BACKUP_CHANNEL_ID`（两项必须同时设置，且不能和主 Bot / 主频道相同）。

启用后：

- 上传时每个加密分块同时写入两个频道（两个账号并行写，总时间约等于慢的那一个；备份写入失败不影响上传，后台会重试；
  主频道写失败时备份里已写的这块也删掉）；
- 下载时主频道读不到（消息被删、频道不可用等）自动改读备份；
- 后台任务每隔一段时间把还没有备份的分块（包括启用前上传的旧文件）从主频道复制过去，并用 sha256 校验；
- **在 Telegram 里直接转发，不重新上传**（可选，云盘在家里电脑上时建议打开）：把**备份 Bot** 也加进**主频道**当管理员
  （不用给任何权限，能读就行；主频道不能开「限制保存内容」）。之后复制分块用 `messages.forwardMessages`（`drop_author`，
  不带「转发自」）在 Telegram 机房里完成，家里的上传带宽只用一次；转发完把备份读回来核对 sha256（只占下载带宽）。
  备份 Bot 不在主频道里、转发失败时自动改回「读出来再上传」，一小时后再试（`service/backup.go` 的 `copyToBackup`）。
  代价：两个账号不再完全隔开，Telegram 那边可能只存一份文件；主频道、主账号被封时备份仍在；
- 永久删除时两边都不删（只从目录里拿掉，可以找回）；
- `GET /api/backup/status` 查看进度：`{"enabled":true,"parts":120,"backed_up":118,...}`。

备份频道连不上时服务照常运行（只用主频道），原因写在日志和状态接口的 `error` 字段里。
备份频道也可以加额外的 Bot（`TG_BACKUP_EXTRA_BOT_TOKENS`，用第二个账号创建，见下一节）。

## 视频中转（可选）

云盘在家里电脑上时，电脑往外送数据的速度（家里宽带上传 + 隧道，实测 2～6 Mbps）远低于手机视频的码率（4K 约 45 Mbps）。
`internal/relay`：另一台机房里的服务（Hugging Face Space，`XIAOJU_RELAY_UPSTREAM=<家里电脑地址>`）只做视频中转，
不连数据库：手机拿着电脑签的链接 `/rl/{id}?exp&sig` 来，中转向电脑 `GET /relay/files/{id}?exp&sig`（带 `X-Relay-Key`，
由管理员令牌算出）要索引（分块位置 + 包裹过的 DEK），用主密钥解开，直接从 Telegram 读分块、解密、按 Range 发回去。
电脑上设 `XIAOJU_RELAY_URL=<中转地址>` 后，视频（和照片的原图）的 `POST /api/files/{id}/link` 多给一个 `stream`；电脑每 5 分钟检查中转
（顺便防止 Space 休眠），不在线时不给 `stream`。网页、App 有 `stream` 先用它，播不了再换回 `url`。部署见
[deploy/windows/README.md](deploy/windows/README.md#视频中转看视频快)（仓库变量 `HF_DEPLOY=relay`）。

照片大图也走中转：中转上另有 `GET /rp/{id}?exp&sig`（和 `/rl/` 同一个签名），从 Telegram 取原图、在机房里缩小成最长边 1600 的 JPEG
（`internal/relay/preview.go`，只缓存在中转内存里约 128MB）。新版中转的 `/healthz` 回 `ok previews`，电脑看到才把 `link` 的
`preview` 换成中转的完整地址，否则照旧是家里电脑的 `/pv/`。网页看大图时还会用 `link?prefetch=1` 提前取左右各两张的大图
（开了格子口令时服务端回 409 `no_prefetch`，不提前取，也不算“看了几张”）。

手机加密上传也能走中转（只在打开 App、夜里充电备份时；锁屏后的后台上传扩展照旧直接传回家里）：手机先给文件生成一把密钥，
`POST /api/sealed/start`（要登录，头部和 `/api/ingest` 一样，体 `{"size","sha256","key"}`）→ 传过的回 `skipped`，否则回
`{"id","part_size","relay","query"}`；手机按 `part_size` 切块、每块用自己的随机 IV 做 AES-256-CTR 加密，`PUT <relay>/{块号}?<query>&offset=`
把密文断点续传给中转（`internal/relay/upload.go`），中转收齐一块就写进 Telegram 主频道、回一张签名收据；全部传完
`POST /api/sealed/{id}/finish` `{"parts":[{"iv","receipt"}]}` 记账。中转只见过密文，家里电脑只经手几百字节的密钥和收据，
备份频道之后由备份同步在 Telegram 里转发。新版中转的 `/healthz` 带 `uploads` 时才开放，否则回 503 `relay_unavailable`，手机走老路。

直播中转：中转上另有 `GET /live?room&role&exp&sig`，和 `/api/agent/v1/stream` 是同一个直播通道（只在中转内存里转）。
中转不认 agent 令牌，由电脑发 5 分钟有效的通行证：`GET /api/agent/v1/stream/relay?room=&role=pub|sub`
（pub 要 upload、sub 要 read）→ `{"url":"wss://<中转>/live?…"}`；没配中转或中转不在线时回 404 `relay_unavailable`。
被控端同时推电脑和中转两条，只往有人看的那条发；看的一端先 Wi-Fi 直连，再中转，最后电脑。见 `internal/api/live_relay.go`。

## 多个 Bot 轮流用（可选）

Telegram 按账号限流。一个 Bot 批量上传、看视频时容易被限速（日志里的 `telegram flood wait`），可以多建几个 Bot 轮流用：

1. 用**同一个账号**找 @BotFather 再建几个 Bot（建议 2–4 个）；
2. 把它们都加成存储频道的管理员（发布、删除消息权限），和主 Bot 一样；
3. GitHub 仓库 Secret `TG_EXTRA_BOT_TOKENS` 填它们的令牌（逗号、空格或换行分隔），重新部署。
   备份频道同理：用第二个账号建，加进备份频道，填 `TG_BACKUP_EXTRA_BOT_TOKENS`。

启用后上传的每个分块、下载的每 1MB 交给手上活最少的 Bot，一样少的轮流（`internal/storage/telegram/pool.go`，思路来自 Teldrive 的
`bot_selector.go` 和 `botgateway/runner.go`）。删除、对账只用主 Bot。额外的 Bot 在服务启动后在后台连接，日志 `extra bot added`；连不上、不是频道管理员的
只记 `extra bot skipped`，不影响服务。用的时候出错这一次改用主 Bot：被 Telegram 拒绝（比如没被加成管理员、文件在别的数据中心）的停用 10 分钟，超时、断线这类临时的错只停 30 秒。
被限速时（日志 `telegram flood wait`，带 `bot`、`method`、`wait`，能看出是哪个 Bot 的哪种请求）那个 Bot（主 Bot 也一样）歇到 Telegram 说的时间，
活马上交给别的 Bot（日志 `handing work to another bot`）；全都在歇时等最早歇完的那个，最多等 2 分钟。
发消息（每个分块一条）每个 Bot 在本地排队，平均 3 秒一条（`client.go` 的 `sendEvery`），Bot 越多总的发送速度越快。
每个 Bot 的登录状态存在主 Bot 会话文件旁边的 `tg-session-bot<数字ID>.json`。

**给 AI 接口专门分一个 Bot**（可选）：新建一个 Bot、加成存储频道的管理员，GitHub 仓库 Secret `TG_AGENT_BOT_TOKENS` 填它的令牌
（几个就逗号分隔），重新部署。或者从已有的额外 Bot 里划一个：仓库变量（Variables）`TG_AGENT_BOTS` 填 `TG_EXTRA_BOT_TOKENS` 里那个 Bot 的数字 ID
（令牌冒号前面那段）。之后 AI agent 接口（`/api/agent/v1`、`/mcp`、AI 要的下载链接、
上传链接 `/u/…`）只用这几个 Bot，被限速时等它们歇完，不去占手机备份、网页用的 Bot；手机备份、网页也不用它们。
专用的 Bot 都出错停用了（比如没加成频道管理员），AI 的请求临时用普通的 Bot。日志里专用的 Bot 是 `extra bot added for the AI agent API only`。
请求是谁发的靠 `storage.WithLane`（`internal/storage/storage.go`）标在 context 上。
两个频道都在 Telegram，防不了 Telegram 整体不可用；重要文件请另外保留原件。

## 数据库自动备份

目录树、文件名、分块在频道里的位置、包裹后的文件密钥全在 PostgreSQL 里：数据库丢了，频道里只剩一堆认不出的加密分块。
所以服务端每天自动把整个数据库导出一次（`internal/dbdump`、`internal/service/dbbackup.go`，迁移 `0019_db_backups`）：

- 导出：一个只读快照事务里逐表 `COPY ... TO STDOUT`，gzip 压缩，再用主密钥**派生**的密钥加密（AES-256-GCM，1MB 一段，
  截断、改动都能发现）。存之前先解一遍确认是好的。**备份里没有主密钥**，没有主密钥打不开，主密钥还是要另外保管好。
- 存三份：① 网盘根目录的「数据库备份」文件夹（网页上能看、能下载；这个文件夹和谷歌云盘配对同步的话谷歌那边也有一份）；
  ② 直接作为一个文件发进**主频道并置顶**；③ 发进**备份频道（另一个账号）并置顶**。只留最新的一条置顶。
- 为什么要发进频道：网盘里那份的文件密钥也在数据库里，数据库丢了就打不开它；频道里那两份不靠数据库，置顶消息就是最新的备份。
- 网盘里留最近 14 份，每个频道留最近 30 份，更旧的自动删掉。`XIAOJU_DB_BACKUP_EVERY` 改间隔（默认 `24h`，最少 `1h`）。
- 状态：`GET /api/backup/status` 的 `db` 字段；网页「备份状态」里有「数据库备份」一栏和「立即备份」按钮（`POST /api/backup/db`）。
- Bot 要能置顶：频道管理员权限里要有“编辑消息”（频道里置顶算编辑）。没有时备份照样发进频道，只是没置顶，状态里会写原因；
  恢复时找不到置顶的备份会扫一遍频道，找文件名是 `xiaoju-db-*.xjdb` 的最新一个。

恢复（数据库没了时）：新建一个**空**的 PostgreSQL 数据库，`XIAOJU_DATABASE_URL` 指向它，其他环境变量（**原来的
`XIAOJU_MASTER_KEY`**、Telegram 的配置）照旧，然后：

```bash
xiaoju dbrestore --check          # 从主频道（不行就备份频道）的置顶消息下载最新的备份，只解密检查，不写数据库
xiaoju dbrestore                  # 下载并恢复进空数据库（先建出备份时的表，导入，再执行之后新加的迁移）
xiaoju dbrestore xiaoju-db-2026-11-03_040000.xjdb   # 用手上的备份文件（从 Telegram 或谷歌云盘下载的）
xiaoju dbbackup out.xjdb          # 手动导出一份
```

恢复只往空数据库里写，里面已经有表时拒绝，不会覆盖。

## 谷歌云盘同步（双向）

网页头像菜单「谷歌云盘同步」：连接谷歌账号，把谷歌云盘里的一个文件夹和网盘里的一个文件夹配对，服务端在后台双向同步
（`internal/gdrive`，迁移 `0018_gdrive`，接口 `internal/api/gdrive.go`）。

- 每 2 分钟看一次有没有变化（谷歌用 changes 接口，网盘看文件夹里条目的个数和最后修改时间），有变化才把两边的目录树对一遍；
  另外每小时整个对一遍。网页上可以「立即同步」。
- 新增、改名、移动、删除两边互相跟着变；删除只进各自的回收站。网盘里的文件不能原地改内容，“改”是旧的进回收站 + 传一个同名的新文件，
  谷歌那边照样是换成新的。谷歌那边改了内容，网盘这边传一个新版本、旧版本进回收站。
- 第一次同步同名文件：内容一样直接配对；不一样两份都留，另一边那份名字后面加“(谷歌)”或“(小橘)”。两边都改了也一样。
- 一次要删的超过 20 个而且超过同步条目的一半，先暂停，网页上点「继续」确认后才删（防止授权出问题、文件夹被移走时清空另一边）。
- 谷歌文档、表格这类在线文件和快捷方式没有可下载的内容，跳过。
- 授权：OAuth refresh token 用主密钥加密存在 `gdrive_accounts`；授权失效时网页上提示重新连接，不会删任何文件。

**配置**（只需一次）：

1. <https://console.cloud.google.com/> 新建项目 → 「API 和服务」→ 启用 **Google Drive API**；
2. 「OAuth 同意屏幕」：用户类型选“外部”，填应用名、邮箱，把自己的谷歌账号加进测试用户；然后**发布应用（推送到正式版）**，
   否则授权 7 天就过期（未经验证的应用只给自己用没问题，授权时点“高级 → 继续”）；
3. 「凭据」→ 创建 OAuth 客户端 ID，类型“Web 应用”，“已获授权的重定向 URI”填 `https://<服务端>/gdrive/callback`
   （网页「谷歌云盘同步」里有这个地址可以复制）；
4. GitHub 仓库 Secrets 加 `GOOGLE_CLIENT_ID`、`GOOGLE_CLIENT_SECRET`，重新运行部署。服务端地址和请求里的域名不一样时
   （如反向代理），设仓库变量 `XIAOJU_PUBLIC_URL`。

## 刷脸登录（Face ID / 指纹）

登录分两步：先输入访问令牌，再用设备的 Face ID / 指纹 / Windows Hello 验证（WebAuthn 通行密钥）。
人脸比对在设备上由系统完成，服务端只保存公钥、校验签名，**不接触任何人脸数据**。

- **开启**：用令牌登录后点右上角头像 →「登录安全」→「在本机开启 Face ID / 指纹」。开启后，**仅凭令牌不能再访问文件**，
  必须刷脸，通过后服务端签发 12 小时的会话（换了令牌，所有会话立即失效）。
- **加设备**：苹果 / 安卓的通行密钥会通过 iCloud 钥匙串 / Google 密码管理器同步到同一账号的设备。
  其他设备：在已登录的设备上「登录安全」→「给新设备生成添加码」（10 分钟、一次有效），新设备登录时点「这台设备还没注册？」输入。
- **丢了设备**：在「登录安全」里移除那台设备。
- **所有设备都丢了**：GitHub 仓库变量 `XIAOJU_PASSKEY_RESET=1` 后重新部署，会清空已注册设备（之后仅凭令牌登录）；
  重新注册后**务必删掉这个变量**再部署一次。
- 统计、备份状态、对账这些不涉及文件内容的运维接口，令牌依然可用（诊断工作流靠它）。
- 绑定的域名默认取 `XIAOJU_CORS_ORIGINS` 里第一个来源（如 `https://<用户名>.github.io`），也可以用
  `XIAOJU_WEBAUTHN_RP_ID` / `XIAOJU_WEBAUTHN_ORIGINS` 指定。网页换了域名，已注册的设备需要重新注册。

## 格子口令

开启后，**看照片、视频时随机抽查**：每看随机 3–7 张（预览和下载都算，在哪个文件夹都一样），打开下一张之前弹出一道格子题，答对才能继续看。
登录本身仍然是 **令牌 → Face ID / 指纹**，不用答题。这样即使别人拿到你已经登录的手机，也翻不了几张相册。

- 弹出一张**随机的 4×4 数字格**（每次都不一样），按你自己设定的规则心算出答案：
  `答案 = 乘数格 × 星期 + 加数格`，周一再加一个你定的数；**周日算 7**。
- 答案**直接点格子里的数字**（如答案 23：先点任意一个 2，再点任意一个 3），点满位数自动提交，没有确认按钮；
  格子下方的小横线表示答案有几位。每张格子都保证 0–9 至少各出现一次，任何答案都点得出来。
- **两次机会**：第一次限时 15 秒；答错或超时，换一张新格子、限时 20 秒（多给 5 秒）；第二次也没答对，**立即退出登录**
  （会话在服务端作废，记在数据库里，服务重启也不会恢复），重新输令牌、刷脸才能再进。
- 弹窗不能关掉跳过；题出了不答、刷新重来，都算用掉一次机会。
- 抽查由服务端执行：额度用完后服务端不再给照片、视频的下载链接，绕过网页直接调接口也一样。随机的张数只在服务端。
- 星期按**出题那一刻**计算（时区默认北京时间，可用 `XIAOJU_TIMEZONE` 修改），页面上会显示出题时间；跨零点作答不受影响。
- 规则（哪两个格子、周一加几）在「登录安全」→「开启格子口令」里点选设置，必须先答对一道练习题（不限时）才会开启。
  规则用主密钥加密后存进数据库，**代码和数据库明文里都没有**，仓库公开也不会泄露。
- 开启后不能再仅凭令牌访问文件接口（抽查要按会话计数）。
- 开启时生成 **10 个恢复码**（只显示一次，每个只能用一次）：刷脸设备丢了时代替刷脸登录；规则忘了时用来关闭格子口令。
  恢复码连续输错 3 次锁定 1 小时。
- 关闭格子口令要当场重新刷脸，并答对一道题（或用恢复码）；关闭后恢复码全部作废。
- 紧急重置：`XIAOJU_PASSKEY_RESET=1` 会同时清空刷脸设备和格子口令。

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/files/{id}/link`、`GET /api/files/{id}/content` | 照片、视频额度用完时返回 `403 {"code":"grid_required"}` |
| `POST` | `/api/auth/grid/challenge` | 出一道抽查题 `{id, grid, weekday, attempt, seconds, digits, …}`（`digits` 是答案位数；需要会话） |
| `POST` | `/api/auth/grid/verify` | `{"id","answer"}` 或 `{"id","timeout":true}`：答对 `{"ok":true}`；第一次没答对 `403 wrong_answer / timeout`；第二次没答对 `401 grid_logout`（会话已作废） |
| `POST` | `/api/auth/passkey/login/finish` | 刷脸通过后返回会话，以及 5 分钟有效的 `ticket`（“刚刚刷过脸”，关闭格子口令时要用） |
| `POST` | `/api/auth/recovery/passkey` | `{"code"}` 用恢复码代替刷脸 → 会话 |
| `GET` | `/api/auth/grid` | 是否开启、剩余恢复码（需要会话） |
| `POST` | `/api/auth/grid/setup/begin`、`/setup/finish` | `{"rule":{"mul","add","monday_bonus"}}` 按新规则出练习题；`{"id","answer"}` 答对后开启，返回恢复码 |
| `DELETE` | `/api/auth/grid` | `{"ticket","id","answer"}` 或 `{"ticket","recovery"}` 关闭（需要会话 + 当场刷脸 + 答题） |

## 快捷指令批量上传

不经过 Safari 的照片选择器：iPhone「快捷指令」一张张读出原图，直接传进根目录的“相册”（或“隐藏相册”）文件夹，几百上千张也不会卡住，
还可以设成每天自动备份新照片。

三个快捷指令，网页头像菜单的「快捷指令批量备份」（或 ＋ 里的同名入口）里各有一个安装按钮，在快捷指令 App 里「添加快捷指令」即可，不用填任何东西：

- **备份照片到小桔云盘**（`shortcuts/backup.cherri`）：**上传「文件」里的一个文件夹**。先在照片 App 里把要传的相簿
  （比如“已隐藏”）全选 → 分享 → 存储到“文件”的一个新文件夹，再运行它：选放进网盘的“隐藏相册”（`X-Xiaoju-Album: hidden`）
  还是“相册”，再选那个文件夹。像断点续传：开始时对整个文件夹列表一次取出所有文件的「名称」「文件大小」（对列表取，
  几个动作就完成），合并成两列文字 `POST /api/ingest/plan`，服务端回答还没传过的是第几个，之后只处理这几个。
  名字去掉“ (2)”序号和扩展名后不分大小写比，大小按“30.4 MB”显示的精度比（1000、1024 进制都试，末位差 1 也算），
  看不懂的大小只比名字（日志 `ingest plan ... unparsed_sizes`，`first_todo` 是前几个要传的文件名原样）；
  清单按 `\n` 拆行、不去掉别的空白（`video_.mov` 原名里那个位置是看不见的字符，上传时被换成“_”，
  以前拆行时 TrimSpace 把它去掉了，每次都被当成没传过），再对不上时去掉空白、控制字符、零宽字符和“_”再比一次（大小必须对得上）；换过手机后编号重复、大小不同的照常上传，服务端改名“名字 (2)”。
  上传时服务端还会按名字 + 精确的字节数再查一次，真传过的不会重复写入（结束时报告“发过去才认出传过”的个数）。
  以前的做法是每个文件在手机上算 `SHA-256("名字|字节数")` 再和 `GET /api/ingest/names` 比对：快捷指令每个文件要执行
  三十多个动作，跳过一个就要 3–5 秒（101 个已传的跳了 8 分钟还没完，用户以为卡住了），而且 `video_.mov` 名字、大小都对，
  摘要却没对上，被重传了一遍，原因没查清。`/names`、`/exists` 和诊断日志还留着，旧版快捷指令也能用。
  上传必须带文件名（`X-File-Name`），没带的返回 400 `missing_name`，快捷指令停下报错；
  以前没带名字传上来、被自动起名“照片 2026-10-16 035540-982f.mp4”的文件，重新运行时按“同文件夹、大小完全一样”认出来，
  改回真名、当作传过。（Cherri 1.3.2 自带的「获取文件的详细信息」把文件放进 `WFFolder` 参数，iPhone 上取到的名字、
  大小全是空的；`backup.cherri` 自己定义了放进 `WFInput` 的版本。）为什么不直接从相册读：
  - 相册的选择器一次选几百张，iOS 要先把每张都准备好放进内存，点完「添加」就卡住或闪退；
  - 「查找照片」的过滤条件在 iPhone 上实测都不生效：编译后写进去的“创建日期晚于 …”一张也查不到，“已隐藏 是 真”被忽略
    （试过 6 种日期写法、4 种“已隐藏”写法，新版 iOS 的确切写法查不到资料）。所以没法按日期分批，也挑不出隐藏的照片。
    以前的「同步相册」（`sync.cherri`，靠日期条件分批传整个相册）因此一张也查不到，已经删掉，由下面两个代替。
- **自动备份新照片**（`shortcuts/newphotos.cherri`）：**直接从相册读**，不用选、不用先存到“文件”。不加条件的「查找照片」
  按创建日期最新的排最前取 300 张（照片、视频都有；“已隐藏”的读不到），对列表一次取出「名称」「创建日期」，
  `POST /api/ingest/plan`（`dates` 代替 `sizes`），只传服务端说没传过的，放进“相册”。全程不弹窗，只发不响铃的通知，
  适合放进「自动化」（“充电器”接上时，或“特定时间”每天一次，选「立即运行」）。第一次要手动运行，授权访问照片（完全访问）、
  连接网盘和共享照片（始终允许）：锁屏时弹不出授权，自动化会失败。
  - 为什么比日期不比大小：相册里的视频要先「编码视频」导出才能传（见下），导出后的大小和相册里显示的不一样；照片也不一定是原样的字节。
  - 同名的靠日期区分：服务端拿手机上的「创建日期」（变成文字时随手机的语言、地区：“2026年10月18日 下午3:04”
    “Oct 18, 2026 at 3:04 PM”“18.10.2026”，`photoDays` 只认年月日，月日分不清先后时两种都算）和文件里读出的拍摄时间
    （`files.taken_at`，按用户时区 `XIAOJU_TIMEZONE` 换成日期）比，前后一天以内算同一个。看不懂的日期、网盘里不知道拍摄时间的文件
    （截图、微信存的图常常没有）只比名字。名字对得上 ≥5 个、日期一个都对不上时，认为是日期没看懂对，全部只比名字
    （日志 `ingest plan: dates ignored, none of them agreed`，带一个手机日期原文）；日期不同被当成另一张的记 `same name, taken on another day`。
  - 回答多一个 `files`（收到几行名字）：和照片张数不一样（有的照片没取到名字，列表少了几行）时不传，免得按“第几张”传错照片。
- **分享到小桔云盘**（`shortcuts/share.cherri`）：在分享菜单里（照片 App、「文件」、微信……选几张 → 分享），选放进“相册”还是
  “隐藏相册”，一张张传。不是从分享菜单打开时自己选照片。传过的服务端按名字 + 精确大小认出来跳过。适合几张、几十张：
  分享菜单一次给几百张，iOS 要先全部准备好，会卡住或停掉快捷指令；大视频在分享菜单里也可能因内存不够被停掉。

**进度**：快捷指令运行时界面上看不到进度，所以用**不响铃的通知**报进度：开始时一条（共几个、传过几个、这次要传几个），
每个视频开始上传时一条（第几个、文件名、大小，大视频要等一会儿），每传 10 个一条，最后汇总（备份照片、分享是弹窗，
自动备份新照片也是通知）。

三个文件都在发布网页时由 `shortcuts/build.py` 自动编译（[Cherri](https://github.com/electrikmilk/cherri)），上传地址取自 `web/config.js`，
并交给 RoutineHub 的 HubSign 服务签名（iOS 15 起快捷指令文件必须签名才能导入；文件里只有上传地址，没有任何密钥）。
签名服务不可用时网页照常发布，只是不显示对应的安装按钮，可以按面板里的步骤自己搭建。构建时：

- Cherri 没有「查找照片」：`newphotos.cherri` 里先用「获取最新的照片」占位（它不含视频），编译后换成
  「查找照片：不加条件，按创建日期最新的排最前，限制 300 张」（`build.py` 的 `PLACEHOLDERS`）；
- Cherri 1.3.2 编译 `else if` 会把“结束”放错位置（后面的操作被关进别的分支、循环的“结束”丢失），所以源码里不用 `else if`，
  `build.py` 也会检查“如果 / 重复”的开始和结束一一对应，不对就不发布。
- **只进不出**：上传接口不需要认证，但只能往“相册”（带 `X-Xiaoju-Album: hidden` 时是“隐藏相册”，别的值一律拒绝；`X-Xiaoju-Album: data` 时是“手机数据”（App 备份的通讯录、日历、提醒事项，默认私密）；App 按手机相册上传时带 `X-Xiaoju-Album-Name`，放进“相册”下面同名的子文件夹，没有就新建，这种上传内容和网盘里已有的一样也照样存一份）里**添加**文件（同名不同内容自动改名，不会覆盖），不能列目录、下载或删除，
  看照片仍然要刷脸和格子口令。代价是知道地址的人都能往“相册”里塞文件（日志里记了上传者的 IP）。
- 文件名（去掉“ (2)”这类序号、不分大小写）和大小都相同的直接跳过，不会重复写入 Telegram，所以中途出错再运行一次即可。
- 照片直接传；**视频先用「编码视频」（Passthrough：原尺寸、不重新压缩）导出成文件再传**——直接拿相册里的视频项上传，
  某些视频（录屏、慢动作、原片在 iCloud）会报 “produced no file representation for type public.mpeg-4” 并停下。
- 大文件收完后写 Telegram 可能要几分钟，而快捷指令等回复超过约 60 秒就算超时：服务端先把整个文件收完、加密存进临时文件，
  写了 10 秒还没写完就先回 200，每 10 秒发一个空格保持连接，写完再发 JSON；文件收完后即使手机断开也会写完（下次运行跳过）。
  临时目录（`XIAOJU_TMP_DIR`）要能放下最大那个视频的密文。
- 每天自动备份：「自动化」→“充电器”（已连接）或“特定时间”，「立即运行」「自动备份新照片」。
  像 iCloud 照片一样，**视频只在连着 Wi-Fi 时传**：用流量时照片照传，视频先跳过（结束时的通知里说留了几个），
  下次连着 Wi-Fi 运行时再传。大视频用流量传容易断，断了只能从头再传（4GB 的视频重传一次要半个多小时）。

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/ingest` | 不需要认证。头部 `X-File-Name`（或 `?name=`，没有扩展名时按内容补上），请求体是文件原始内容；新文件 `201 {"result":"uploaded"}`，已存在 `200 {"result":"skipped"}`，网盘里已有内容一样的 `200 {"result":"skipped","same_content":true}` |
| `OPTIONS` | `/api/ingest` | iPhone App（`ios/`，PhotoKit 后台上传）上传前问支不支持断点续传：现在回 `501`，日志记 `ingest preflight` |

**文件名**：快捷指令先把文件名做 URL 编码再放进 `X-File-Name`（服务端解码）。以前直接放中文，iOS 的请求头放不了，
遇到第一个中文字就把后面（连扩展名）全丢了：“video_啦啦啦….mov”存成了“video_.mov”，“@奶茶文.mp4”存成了“@ (3).mp4”，
上传计划也认不出来，每次运行都重发一遍。已经存成截断名字的，上传计划（手机发来的完整名字 + 大小）和上传时
（完全一样的字节数）认出来就改回真名（`api/cutnames.go`）。

**进度日志**：大文件每收 256MB 或每隔 1 分钟记一条 `ingest progress`（收到多少、速度、预计还要多久）；手机断网等原因没传完时记 `ingest interrupted`（收到多少、共多少）。

**边收边写**：大视频收好一个分块就在后台写进 Telegram，接着收下一块（`service.partWriter`），不再收完整个文件才开始写
（2.8GB 的视频以前收 47 分钟、再写 12 分钟）；临时目录里最多同时三块。
写某一块时 Telegram 连接断了一下（“engine forcibly closed”），隔 3 秒、10 秒、30 秒再写这一块（`service.putPart`），
不让整个文件失败：4GB 的视频要写十几块，以前几乎总有一块碰上，快捷指令从头再传也一样。

**没传上去时自动重试**：上传失败（服务端在部署、网络断了一下、被限速）时，快捷指令等 1 分钟、2 分钟各再试一次，不用停下来让人重新运行。
不需要认证的接口按 IP 限速（`api/ratelimit.go`：上传每分钟 120 个，问“传过没有”每分钟 60 次），超过回 429。
Hugging Face 门口另外按 IP 限流：手机这个 IP 一段时间里请求太多（照片网格快速滑过几千张缩略图），Hugging Face 直接回 429
（不经过服务端，响应里没有 `error` 字段，App 以前只显示「HTTP 429」）。App 收到 429 时所有请求一起等一会儿再试
（`ios/App/RateGate.swift`），缩略图同时最多下 6 张，滑出屏幕还没轮到的不发。

**按内容去重**：快捷指令传来的文件，收完（加密存进临时文件）、写 Telegram 之前先看网盘里有没有内容完全一样的
（整个文件 SHA-256 相同，不在回收站里；传进隐藏相册时只认私密文件夹里的那份，免得照片因为“相册”里有一份就一直露在外面）。
有就不再存，并在 `content_aliases` 记下手机上的名字和大小：之后的上传计划、`exists`、`names` 都把它当作传过，
不会每次运行都再发一遍（比如照片在网盘里改过名、挪到了别的文件夹）。那个文件永久删除时这条记录跟着删，再运行就会重新传。
回复里不说是网盘里哪个文件（这个接口不用认证）。

## 对账与清理残块

服务重启时正在进行的上传、删除失败等情况，会在频道里留下不属于任何文件的“残块”。

- **自动**：每小时清理中断超过 6 小时的上传（删除它已传上去的分块和记录）。
- **手动对账**：`GET /api/maintenance/reconcile` 扫描两个频道并与数据库逐一核对，只出报告；
  `POST` 同一地址执行修复和清理。也可以在 GitHub Actions 里运行 “Diagnose Hugging Face Space”，选 `report` 或 `apply`。

执行时：

- 备份频道缺失的分块 → 清除备份记录，后台同步重新复制；
- 主频道缺失、备份完好的分块 → 从备份复制回主频道（校验 sha256）；
- 两边都缺失 → 只报告（`lost`），不做任何改动；
- 残块只在**同时满足**以下条件时删除：是本程序上传的分块（文件名 `<文件ID>.partNNNN`，手动发的消息永远不碰）；
  没有任何分块记录引用它（包括回收站和上传中的文件）；文件名里的文件 ID 在数据库中不存在；超过 24 小时；
  并且这次扫描找到了该频道登记过的全部分块（否则认为扫描不完整，这个频道一个也不删）。

## 路线图

- [x] **MVP**：单 Bot、单频道；目录 / 上传 / 下载 / Range / 回收站；分块加密；网页前端（GitHub Pages）
- [x] 多 Bot 轮流上传下载、下载并发预读、请求主动排匀、网页断点续传（上传会话）、按内容去重（SHA-256）
- [ ] V1：回收站清理任务、本地热点缓存
- [x] 双备份：另一个账号的备份频道双写，主频道读取失败自动切换，旧文件后台补齐
- [x] 数据库自动备份：每天加密导出，存进网盘文件夹和两个频道的置顶消息，`xiaoju dbrestore` 不靠数据库恢复
- [x] 分享链接、大图预览、实况照片、重复文件清理、定期检查分块、回收站自动清空、添加到主屏幕
- [ ] V2：WebDAV、按消息说明重建元数据
- [x] 照片墙：缩略图网格、大图左右滑动、双指缩放
- [ ] V3：多用户与配额、S3/R2 驱动

## 风险提示

把 Telegram 当作存储后端属于非常规用法：账号或 Bot 可能被限制，没有可用性保证（SLA）。
适合个人 / 小团队自用；重要数据请另行备份，**主密钥必须另外备份**——数据库服务端每天自动备份（见“数据库自动备份”），但备份要用主密钥才能解开。

## 参考

- [Teldrive](https://github.com/tgdrive/teldrive)：同样把文件存进 Telegram 频道的开源网盘，也用 gotd/td + PostgreSQL。
  这里参考了它 1.x 版（MIT 许可，Copyright (c) 2024 divyam234）的三个做法，代码是自己写的：下载时并发预读几块
  （`internal/reader/tg_reader.go`）、多个 Bot 轮流用（`internal/tgc/bot_selector.go`）、请求限速的默认值。
  它 2.0 版（2026-10 重写）删掉了许可证，那一版的代码没有用；按内容去重、断点续传只参考了思路。
- 地名数据：[GeoNames](https://www.geonames.org)（CC BY 4.0），见「自动标签」。
- 用到的库：[gotd/td](https://github.com/gotd/td)（MIT）、[pgx](https://github.com/jackc/pgx)（MIT）、
  [go-webauthn](https://github.com/go-webauthn/webauthn)（BSD-3）、[google/uuid](https://github.com/google/uuid)（BSD-3）、
  `golang.org/x/time`（BSD-3）；镜像里的 libvips、ffmpeg 作为独立程序调用；快捷指令用 [Cherri](https://github.com/electrikmilk/cherri) 编译。

## 开发交接（给接手的人）

> 2026-10-16 写，记录到这一刻为止的状态、正在进行的事和踩过的坑。用户用中文沟通，在 iPhone 上实测，
> 偏好：界面简洁、提示少、点击操作、有“科技感”；改完直接合并到 `main` 部署（开发分支 `claude/grid-passcode`）。

### 线上部署

- 网页：GitHub Pages `https://langhua98.github.io/xiaoju-cloud/`（`.github/workflows/pages.yml`：发布 `web/`，
  给 `version.json` / `?v=` 打提交号，并编译、签名三个快捷指令 `xiaoju-backup.shortcut`、`xiaoju-newphotos.shortcut`、
  `xiaoju-share.shortcut`；签名失败时沿用网上现在那一份）。
- 服务端：家里 Windows 电脑（Tailscale 地址 `https://node.tail823dbd.ts.net`；HF Space 部署见`.github/workflows/deploy-hf.yml`：
  `test`（带 PostgreSQL 的 `go test`）→ `image`（`image.yml`：构建镜像，在镜像里实际生成 JPEG / HEIC / 视频缩略图）→ `deploy`）。
  只改 `web/**`、`shortcuts/**`、文档时不部署服务端。
- **部署不打断上传**：`deploy.py` 改 Secrets、上传源码之前（这两样都会让 Space 重启）先问服务端
  `GET /api/maintenance/activity`，等上传停了 3 分钟再部署，最多等 60 分钟（手动运行时可以填 `max_wait_minutes`，0 是马上部署）；
  等满了照样部署，快捷指令会等 3 分钟重试。服务端是旧版本、连不上时直接部署。
- **定期检查**（`service/scrub.go`）：启动 10 分钟后开始，后台一块一块把分块从两个频道下载下来核对 sha256，每块 30 天查一次。
  主频道的坏了从备份修，备份坏了重新复制，两份都坏了记在 `file_parts.verify_error`，备份状态里显示。读的时候网络出错不算坏，先停下。
- 推到 `main` 两条流水线同时跑。快捷指令签名用 RoutineHub 的 HubSign，**有频率限制**（常见 429，`build.py` 会等 30/60/90 秒重试），
  不要短时间内反复推送；`shortcut.yml` 只在开发分支上跑。
- 查线上状态：手动运行 `diagnose-hf.yml`（`reconcile` 选 `none` 就只读）：备份状态、网盘统计、Space 最近的日志
  （只保留 backup / ingest / WARN / ERROR 行，能看到每个批量上传的文件名和放进的文件夹）。
  **仓库是公开的，Actions 日志也公开**——日志里会出现上传的文件名，别往日志里打更敏感的东西。
- 这个沙箱里访问不了 hf.space、github.io、iCloud、Azure blob；能访问 api.github.com、npm、PyPI、Go 代理。

### 这次会话做了什么（按时间）

1. **格子口令**（`internal/auth/grid.go`、`internal/api/grid.go`、网页 `mountGridQuiz`）：规则 `乘数格 × 星期 + 加数格`（周一另加），
   看照片 / 视频随机 3–7 张抽查一次，两次机会（15 秒 + 20 秒），都错就作废会话（`revoked_sessions`）。缩略图不计数。
2. **网页自动更新**：旧页面发现 `version.json` 变了就自动换新（登录状态存在 `sessionStorage`）。
3. **缩略图 + 照片墙**：`internal/thumb`（vips 处理照片含 HEIC，ffmpeg 通过本机 HTTP + Range 截视频首帧），
   加密存在 `thumbnails` 表；`/thumb/{id}` 签名链接；网页网格视图、大图左右滑、双指 / 双击缩放、下滑关闭（`web/app.js` 的
   “网格与缩略图”“大图查看”两节）。浏览器端用 Playwright 测过（沙箱里的 Chromium 不能解 H.264，MOV 显示“加载失败”是正常的）。
4. **批量上传接口** `POST /api/ingest`（只进不出、不需要认证）：写 Telegram 期间发空格心跳防止快捷指令 60 秒超时；
   `X-Xiaoju-Album: hidden` 放进“隐藏相册”；`GET /api/ingest/exists` 先问传过没有；没带文件名直接 400 `missing_name`；
   以前被自动起名“照片 日期 时分秒-xxxx.ext”的文件，重新上传时按同文件夹同大小认出来改回真名（`uploadedBefore`）。
5. **快捷指令**（`shortcuts/*.cherri`，`shortcuts/build.py` 编译、补丁、检查嵌套、签名）。来回改了很多版，结论见下面“快捷指令的坑”。
6. **按拍摄时间排序**（迁移 `0009_taken_at`，`internal/thumb/taken.go`）：拍摄时间在生成缩略图时读出来。`thumbnails.version`
   记录缩略图是哪一版程序生成的（`meta.ThumbnailVersion`），服务启动时 `BackfillThumbnails` 把旧版本的、还没有缩略图的照片视频
   在后台一个个重新生成一遍（日志 `thumbnail backfill started / finished`）；以后再要给缩略图加东西，把版本号加一就会自动补。
7. **快捷指令「自动备份新照片」「分享到小桔云盘」**，以及服务端按“名字 + 拍摄日期”认同名照片（见上面快捷指令一节）。
8. **每个文件夹的照片、视频数**、进了文件夹统计只算这个文件夹（`/api/stats?folder=`）。
9. **网页重新设计**（上面“界面”）：服务端加了迁移 `0010`（`files.private`、`ingest_checks`）、`PATCH /api/files/{id}`、
   回收站（`/restore`、`/api/trash`、永久删除文件夹）、文件夹封面、`/api/backup/phone`；CORS 预检加了 `PATCH`。
   网页 `app.js` 的“目录浏览”到“时间滑条”几节、“顶栏菜单、＋、弹窗”一节是新写的；登录、刷脸、格子口令、大图查看、上传基本没动。
   Playwright 在手机尺寸（深色、浅色）和电脑宽屏上走过：相册卡片、日期分组、滑条、长按多选、删除撤销、移动、私密相册遮住 /
   刷脸解锁（虚拟验证器）/ 切后台重新遮住、回收站恢复 / 永久删除、上传去重、备份状态。
10. **参考 Teldrive 做的几件事**（2026-10-19）：下载并发预读（`telegram/driver.go` 的 `rangeReader`）、请求主动排匀（`client.go` 的 `pace`）、
    多个 Bot 轮流（`telegram/pool.go`，`TG_EXTRA_BOT_TOKENS`，默认不启用）、按内容去重（迁移 `0011`：`files.sha256` 索引、
    `content_aliases`；`meta/content.go`、`/api/files/known`、上传 `dedupe=1`、快捷指令上传）、网页断点续传（迁移 `0012`
    `upload_sessions`；`service/resumable.go`、`api/uploads.go`，CORS 预检加了 `PUT`）。去重用的是服务端本来就在存的
    SHA-256（旧文件都有，不用补算；浏览器、快捷指令也都能算），没用 Teldrive 的 BLAKE3。
    Go 测试：`TestRangeReader*`、`TestPace*`、`TestPool*`、`TestContentDedupe`、`TestResumableUpload`（含服务重启、断开、
    新请求接手）。网页用 Playwright 走过：改名的照片 / 视频按内容跳过、上传中途断网接着传、刷新页面后接着传、上传中服务端重启
    接着传、70MB 文件在浏览器里分段算的 SHA-256 和服务端一致、旧服务端时退回一次传完。
11. **第二轮**（2026-10-19）：快捷指令中文文件名修复（URL 编码 + 服务端改回截断的名字）和失败重试、大图预览、实况照片、重复文件、
    分享链接（迁移 `0013_shares`）、添加到主屏幕、边收边写、部署前等上传停下、定期检查（迁移 `0014_part_checks`）、
    回收站 30 天自动清空、不需要认证的接口限速。Go 测试：`TestRestoreCutNames`、`TestPreviewLinks`、`TestShares`、
    `TestSpoolWritesWhileReceiving`、`TestScrubAndTrashExpiry`、`TestIPLimiter`、`TestActivity`，`TestContentDedupe` 里加了重复文件。
    Playwright 走过：预览 1600px、放大换 3200px 原图、实况标记和播放按钮、重复文件清理、回收站提示、分享（错密码、对密码、
    分享页大图、撤销后失效）、主屏幕配置。快捷指令改了以后要在网页上重新安装才生效。

12. **AI agent 接口**（2026-10-22）：令牌 + 权限 + 文件夹范围 + 额度 + 审计撤销 + 危险操作审批 + MCP，网页「AI 助手」，
    见上面「AI agent 接口」。和 AI 上传链接（#35）合并成一张 `agent_tokens` 表（迁移 `0016` 把 `drop_links` 搬过去），
    上传共用 `storeInto`。Go 测试 `TestAgentAPI`、`TestDropLinks`；网页用 Playwright 在手机尺寸走过：发令牌、令牌列表、
    操作记录撤销、待批准红点、拒绝、批准永久删除。

### 正在进行（交接时的状态）

- 用户在把 iPhone 的**隐藏相册（1561 个文件，约 910 张照片、650 个视频）** 传进网盘根目录的“隐藏相册”文件夹：
  照片 App 全选 → 存储到“文件”（我的 iPhone 里的一个文件夹）→ 运行「备份照片到小桔云盘」选“隐藏相册”和那个文件夹。
- 修复前传上去约 20 个没有名字的文件（名字是“照片 2026-10-16 03xxxx-xxxx.*”），重新运行时会被自动改回真名，不会重复。
  传完可以在网页里确认“隐藏相册”里没有剩下这种名字的文件。
- 修复（提交 `da072e0`）刚推上去，等部署完让用户删掉旧快捷指令、重装、在快捷指令 App 里重新运行。
- 用户的下一步计划：隐藏相册传完 → 传**整个相册** → 之后**只传新照片**。
  整个相册：照片 App「图库」全选存到“文件”，用「备份照片」选“相册”（几千张要分几次存，没验证过一次存多少不卡）；
  新照片：「自动备份新照片」+ 自动化（2026-10-19 写好，等隐藏相册这批传完再部署，部署会重启服务端、打断正在传的文件）。
  以后新加进隐藏相册的照片「自动备份新照片」读不到，还是用「备份照片」。
- iPhone 默认开着「设置 → App → 照片 → 使用面容 ID」：开着时系统不把隐藏的照片交给任何 App（PhotoKit 拿到的隐藏相册是空的，
  `includeHiddenAssets` 也没用），App 自动备份读到 0 张，以前还显示成都备份过了。现在「备份 → 隐藏相册」说明怎么关，
  不想关的可以从系统照片选择器手动选（`ios/App/HiddenBackupView.swift`）。2026-11-05 日志：隐藏相册只取了名字，没有 plan，即 App 读到 0 张。

### 快捷指令的坑（都在 iPhone 上实测过）

- **「查找照片」的过滤条件在新版 iOS 上不生效**：`build.py` 编译后写进去的条件，`backup` 的「🔧 诊断」（已删，见提交
  `45ecbf6`）结果是：6 种日期写法（文字 / 日期变量、放在 Values / 最外层 / VariableOverrides、操作符 0/2/3）**一张都查不到**；
  4 种“已隐藏”写法（`Bool` 放最外层或 Values 里）**都被忽略**（和不加条件结果一样）。不加条件、按创建日期排序、限制张数是好的
  （查 300 张没问题）。新版 iOS 的确切写法查不到资料；最靠谱的办法是让用户在快捷指令 App 里手动做一个带条件的「查找照片」，
  导出 / 发来看真实的 plist（签名后的 `.shortcut` 是 AEA 归档，需要自己解）。
  - 所以靠日期条件分批的 `sync.cherri`（同步相册）查不到照片，已经删掉；只传新照片改成「自动备份新照片」：
    不加条件取最新的 300 张，问服务端哪些没传过（见上面 `newphotos.cherri`）。
  - 不靠过滤条件的分批办法：不加条件的「查找照片」按创建日期最旧的排最前、限制 `已处理数 + 30` 张，再用「获取列表中的项目」
    取最后 30 张；进度存“已处理到第几张 + 最后一张的拍摄时间（毫秒）”，取到的照片先按时间跳过处理过的（防止中间删了照片错位）。
    隐患：越往后一次查的张数越多，几千张时的内存没验证过。
  - 只传新照片可以用「获取最新的照片」（不加条件，按时间倒序）再按拍摄时间跳过已处理的。
- **相册选择器一次选几百张会卡死或闪退**（iOS 先把每张都准备好放进内存），网页的相册选择器也一样，所以别用选择器传大量照片。
- **Cherri 1.3.2 的 bug**：`else if` 编译后“结束”放错位置（只用 `if/else` 嵌套，`build.py` 会检查嵌套）；
  `getFileDetail` 把文件放进 `WFFolder`（应该是 `WFInput`，取到的全是空的，`backup.cherri` 自己定义了 `fileDetail`）；
  `resp['key']` 会编译成读取文件属性（要先「从输入获取词典」再「获取词典值」）；`==` 比较要先把值转成文字变量 `"{x}"`。
- **「此操作无法在当前用户界面中运行」**：快捷指令运行时 App 进了后台、熄屏或锁屏，「获取 URL 的内容」就会报这个错；
  新装的快捷指令第一次联网要弹窗授权，新版 iOS 的简化运行界面弹不出来也报这个错——让用户在编辑界面点 ▶ 运行一次、选“始终允许”。
  授权过（始终允许）以后，用户实测切到别的 App 也会在后台继续传（灵动岛上有进度圈），锁屏后会不会停还没验证过。
  长时间上传还是让用户把自动锁定设成“永不”、插着电。
  2026-10-18：开始时取名字摘要的 GET 里带了第一个文件的名字、大小（诊断用），在编辑界面点 ▶ 也报这个错（弹不出授权）；
  去掉这些从文件取出的头部就恢复了。所以除了上传本身，别把文件的信息放进别的请求。
- 编码视频（「编码视频」Passthrough）在从相册直接读视频时需要；从“文件”传就不用了。
- 发通知用不响铃的（`showNotification(..., false)`），每 10 个一条，是唯一能在运行中看到进度的办法。

### 其他注意

- Telegram 写入有频率限制（每个 Bot 在一个频道里大约每分钟 20 条，日志里会看到 `telegram flood wait`），上传上千个文件要一两个小时以上；
  加几个额外的 Bot 可以分摊（见“多个 Bot 轮流用”）。
- **上传速度**（2026-10-16 实测，手机走蜂窝网络）：小照片每个约 5–6 秒（固定开销：快捷指令动作、网络往返、两次写 Telegram），
  大视频约 1 MB/s。快捷指令是一个接一个传的，每个文件都要等服务端写完 Telegram 才传下一个。批量上传的日志行
  `ingested ... receive=… store=…` 分别是手机传到服务端、写进 Telegram 的用时，用来判断慢在哪边。
- 用户上传期间跑 `diagnose-hf.yml` 要选 `reconcile: none`：对账会扫描整个频道，触发 Telegram 限流（30 秒），拖慢正在进行的上传。
- 缩略图存在数据库里，每张 10–20 KB；用户用的是免费 PostgreSQL，照片多了注意容量。
- 测试：`XIAOJU_TEST_DATABASE_URL=... go test -race ./...`；`internal/thumb` 的测试需要 ffmpeg（HEIC 测试需要 vips，没有就跳过）。
  `TestIngest` 里改过 `ingestHeartbeat` 的地方要及时改回来（曾经因此在 CI 上偶发失败、挡住部署）。
- 本地看网页：起服务端（`XIAOJU_STORAGE=local`）+ `python3 -m http.server -d web`，`web/config.js` 指向本地服务端；
  Playwright 用 `/opt/pw-browsers/chromium`。
