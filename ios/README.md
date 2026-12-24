# 小桔备份（iPhone App，测试版）

> 还没编译通过、也没在真机上试过：装到手机上要签名（免费的要借电脑装一次 SideStore，或者每年 99 美元的开发者账号），
> 暂时搁置。现在的自动备份用快捷指令「自动备份新照片」。

目标是像 iCloud 照片一样：新拍的照片、视频由系统在后台自动传进小桔云盘的「相册」，锁屏、切到别的 App 也照样传。
用的是苹果 iOS 26.1 起开放给第三方备份 App 的 PhotoKit「后台上传扩展」
（[Uploading asset resources in the background](https://developer.apple.com/documentation/photokit/uploading-asset-resources-in-the-background)），
这里用 iOS 26.1 的 `PHBackgroundResourceUploadExtension`（iOS 27 起有新的 async 版本 `PHBackgroundResourceUploadJobExtension`，但 GitHub 的 Mac 机器上还只有 iOS 26.5 的 SDK；旧接口在 iOS 27 上照样能用），**需要 iOS 26.4 以上**（建任务的接口从 26.4 才有）。

这一版只验证流程：

- `App/`：主 App。底栏「照片 · 相簿 · 文件 · 我的」和右边的搜索直接看云盘（第一次点「登录」，系统登录窗口打开网盘网页，输入令牌、刷脸后自动回到 App，会话存在钥匙串里，12 小时有效；开启了格子口令时看照片会弹格子题）。每页右上角写着备份状态（「备份中 · 还剩 128」），点开是备份中心：一个「自动备份」开关，进度环和「手机上 / 已备份 / 还剩」，没传上去的可以重试，「备份哪些照片」里选要单独存成相册的手机相册。备份中心右上角「诊断」里有服务端地址和「现在上传最新的一张」。
  看照片：「照片」页底部「年 / 月 / 全部」，滚动时右边出现时间轴，拖到某个月松手就跳过去；「相簿」最上面「自动整理」按自动标签分，「地点」是地图（MapKit，按拍摄坐标聚成一叠一叠）。
  搜索、时间轴、地图要云盘（服务端）是带 `/api/tags`、`/api/map`、`/api/library`、`/api/folders/{id}/timeline` 的版本；老版本时这些不显示或提示更新。
  删除：「照片」「相簿」的网格上横着一划直接进多选，划过的都选上，再上下移动选一整片（贴边自动滚动），日期右边「选择」选一整天；「文件」页和回收站点「选择」后在勾选圈那一列上下划连着勾。删除后底部可以撤销。
- `Extension/`：后台上传扩展。第一次被调用时记下当时的相册变更令牌，之后只传新加进相册的照片（照片原图、视频原片、实况照片的视频部分），
  每个资源一个上传任务，`POST /api/ingest`（和快捷指令同一个接口，不需要认证，名字 + 大小相同的跳过）。
- 上传前系统会先发 `OPTIONS /api/ingest` 问支不支持断点续传，服务端现在回 501（不支持），日志里记 `ingest preflight`。
  之后会实现 IETF 断点续传协议，大视频断网后能接着传。

## 编译和安装

仓库里不放 Xcode 工程。在 Actions 里手动运行 `.github/workflows/ios.yml` 在 GitHub 的 Mac 机器上 `xcodegen generate` 再编译。
服务端地址默认是 `web/config.js` 里那个，设了仓库变量 `XIAOJU_API_URL` 时用它。

**TestFlight（推荐）**：需要付费的苹果开发者账号（每年 99 美元），全程只用手机。

1. 在 App Store Connect →「用户和访问」→「集成」→「App Store Connect API」生成一个团队密钥（权限「App 管理」），下载 .p8。
2. 仓库 Settings → Secrets and variables → Actions 新建：`ASC_KEY_ID`（密钥 ID）、`ASC_ISSUER_ID`（Issuer ID）、
   `ASC_KEY_P8`（.p8 文件全文）、`APPLE_TEAM_ID`（团队 ID）。
3. 在 App Store Connect 新建 App「小桔备份」，套装 ID `com.langhua98.xiaoju.backup`（列表里没有的话，先让工作流跑一次，
   自动签名时会注册上）。
4. 之后每次手动运行工作流，自动签名、上传 TestFlight（编号是工作流的运行次数）。处理完后在手机的 TestFlight 里安装
   （自己是「内部测试员」，不用等审核）。

**没签名的 .ipa**：每次也会发布到 Release「ios-test」（每次覆盖），可以用自己的证书签名安装（如 SideStore + 自己的 Apple ID）。

## 试一下

1. 打开「小桔备份」→「备份」，允许访问**所有**照片；点右上角「诊断」→「现在上传最新的一张」，看到 HTTP 200 / 201 说明手机到服务端是通的。
2. 打开「自动备份」，拍一张新照片，锁屏等一会儿（系统挑时机，可能几分钟到几小时），再去网页上看「相册」。
   服务端日志里会先看到 `ingest preflight`，再看到 `ingest receiving`。
