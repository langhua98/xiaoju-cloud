import Photos
import SwiftUI

// 「我的」页：网盘用了多少、备份状态，以及不常用的功能：分享的链接、回收站、重复文件、释放手机空间、
// 恢复到手机、在网页里打开、退出登录。
struct MeView: View {
    @ObservedObject private var cloud = Cloud.shared
    @ObservedObject private var auto = AutoBackup.shared
    @State private var stats: DriveStats?
    @State private var showWeb = false

    var body: some View {
        NavigationStack {
            List {
                if cloud.signedIn { Section { storage }.listRowBackground(Palette.card) }
                Section {
                    // 推进去（不是全屏盖住），右滑就回到「我的」
                    NavigationLink { BackupView(pushed: true) } label: {
                        HStack {
                            BackupRing().allowsHitTesting(false)
                            VStack(alignment: .leading) {
                                Text(auto.running ? "备份中" : auto.failures.isEmpty ? "备份" : "\(auto.failures.count) 个没传上")
                                Text(auto.running ? "查看进度" : auto.lastFinished.map { "上次 \($0.formatted(.relative(presentation: .named)))" } ?? "还没备份过")
                                    .font(.caption).foregroundStyle(.secondary)
                            }
                        }
                    }
                }
                .listRowBackground(Palette.card)
                Section {
                    if cloud.signedIn {
                        NavigationLink { SharesView() } label: { TileLabel("分享的链接", symbol: "link", color: .fileDocument) }
                        NavigationLink { TrashView() } label: { TileLabel("回收站", symbol: "trash.fill", color: .fileOther) }
                        NavigationLink { DuplicatesView() } label: { TileLabel("重复文件", symbol: "square.on.square.fill", color: .fileVideo) }
                    }
                    NavigationLink { FreeSpaceView() } label: { TileLabel("释放手机空间", symbol: "iphone", color: .fileAudio) }
                    Button { Restorer.shared.show = true } label: { TileLabel("恢复到这台手机", symbol: "clock.arrow.circlepath", color: .brand, chevron: true) }
                }
                .listRowBackground(Palette.card)
                Section {
                    Button { showWeb = true } label: { TileLabel("在网页里打开", symbol: "safari", color: .fileDocument, chevron: true) }
                    if cloud.signedIn {
                        Button(role: .destructive) { ThumbLoader.shared.forgetAll(); cloud.signOut() } label: { TileLabel("退出登录", symbol: "rectangle.portrait.and.arrow.right", color: .danger, titleColor: .danger) }
                    }
                } footer: {
                    Text("退出登录只影响在 App 里看照片、文件，自动备份照常跑。")
                }
                .listRowBackground(Palette.card)
                Section {
                    LabeledContent("版本", value: Self.version)
                }
                .listRowBackground(Palette.card)
            }
            .scrollContentBackground(.hidden)
            .background(Palette.bg)
            .navigationTitle("我的")
            .refreshable { await Task { await load() }.value }
            .task { await load() }
            .sheet(isPresented: $showWeb) {
                if let url = cloud.webURL { SafariView(url: url) { showWeb = false }.ignoresSafeArea() }
            }
        }
    }

    // 「0.1（构建 32）」：构建号就是打包时工作流的运行次数，和 Release「ios-test」、安装包文件名里的对得上
    static let version: String = {
        let info = Bundle.main.infoDictionary ?? [:]
        let short = info["CFBundleShortVersionString"] as? String ?? "?"
        let build = info["CFBundleVersion"] as? String ?? "?"
        return "\(short)（构建 \(build)）"
    }()

    // 白云 +「云盘存储」，大字总量，分段存储条，下面每类一栏：数量大字、大小小字
    private var storage: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack {
                Label("云盘存储", systemImage: "cloud.fill")
                    .font(.subheadline.weight(.semibold))
                    .labelStyle(CloudLabelStyle())
                Spacer()
                Text("不限容量")
                    .font(.caption2.weight(.semibold)).foregroundStyle(Color.brand)
                    .padding(.horizontal, 9).padding(.vertical, 3)
                    .background(Color.brand.opacity(0.14), in: Capsule())
            }
            Text(stats.map { shortSize($0.bytes) } ?? "—")
                .font(.system(size: 30, weight: .bold)).monospacedDigit()
            if let s = stats, s.bytes > 0 {
                let parts = categories(s).filter { $0.bytes > 0 || $0.n > 0 }
                GeometryReader { geo in
                    let gaps = CGFloat(max(0, parts.filter { $0.bytes > 0 }.count - 1)) * 2
                    HStack(spacing: 2) {
                        ForEach(parts.filter { $0.bytes > 0 }) { p in
                            RoundedRectangle(cornerRadius: 2).fill(p.color)
                                .frame(width: max(2, (geo.size.width - gaps) * CGFloat(p.bytes) / CGFloat(s.bytes)))
                        }
                    }
                }
                .frame(height: 10)
                .clipShape(Capsule())
                LazyVGrid(columns: Array(repeating: GridItem(.flexible(), alignment: .leading), count: 3), alignment: .leading, spacing: 10) {
                    ForEach(parts) { p in legend(p) }
                }
            }
        }
        .padding(.vertical, 6)
    }

    private struct Category: Identifiable {
        let name: String, color: Color, n: Int, unit: String, bytes: Int64
        var id: String { name }
        var count: String { "\(n.formatted()) \(unit)" }
    }

    // 照片、视频、文档、音频、压缩包、其他；老服务器没有细分时，文档、音频、压缩包都是 0，全算在「其他」里
    private func categories(_ s: DriveStats) -> [Category] {
        let docs = s.documents ?? 0, audios = s.audios ?? 0, archives = s.archives ?? 0
        let docBytes = s.documentBytes ?? 0, audioBytes = s.audioBytes ?? 0, archiveBytes = s.archiveBytes ?? 0
        let otherBytes = max(0, s.bytes - s.photoBytes - s.videoBytes - docBytes - audioBytes - archiveBytes)
        return [
            Category(name: "照片", color: .filePhoto, n: s.photos, unit: "张", bytes: s.photoBytes),
            Category(name: "视频", color: .fileVideo, n: s.videos, unit: "个", bytes: s.videoBytes),
            Category(name: "文档", color: .fileDocument, n: docs, unit: "个", bytes: docBytes),
            Category(name: "音频", color: .fileAudio, n: audios, unit: "个", bytes: audioBytes),
            Category(name: "压缩包", color: .fileArchive, n: archives, unit: "个", bytes: archiveBytes),
            Category(name: "其他", color: .fileOther, n: max(0, s.others - docs - audios - archives), unit: "个", bytes: otherBytes),
        ]
    }

    private func legend(_ p: Category) -> some View {
        VStack(alignment: .leading, spacing: 1) {
            HStack(spacing: 5) {
                Circle().fill(p.color).frame(width: 8, height: 8)
                Text(p.name)
            }
            .font(.caption).foregroundStyle(Palette.sub)
            Text(p.count).font(.subheadline.weight(.semibold)).monospacedDigit()
            Text(shortSize(p.bytes)).font(.caption2).foregroundStyle(Palette.sub).monospacedDigit()
        }
    }

    // 「327.7 GB」：只留一位小数
    private func shortSize(_ bytes: Int64) -> String {
        let units = ["B", "KB", "MB", "GB", "TB"]
        var v = Double(bytes), i = 0
        while v >= 1000, i < units.count - 1 { v /= 1000; i += 1 }
        return i == 0 ? "\(bytes) B" : String(format: "%.1f %@", v, units[i])
    }

    private func load() async {
        guard cloud.signedIn else { return }
        stats = try? await cloud.get("/api/stats", as: DriveStats.self)
    }
}

// 分享的链接：看谁分享了什么、看过几次，可以复制链接或取消（取消后立刻失效）。提取码只在生成时显示。
struct SharesView: View {
    @State private var shares: [CloudShare] = []
    @State private var error = ""

    var body: some View {
        List {
            if !error.isEmpty { Text(error).foregroundStyle(.red) }
            ForEach(shares) { share in
                VStack(alignment: .leading, spacing: 4) {
                    Text(share.file?.name ?? "已删除的文件").lineLimit(1)
                    Text(detail(share)).font(.caption).foregroundStyle(share.expired ? .red : .secondary)
                }
                .swipeActions {
                    Button("取消分享", role: .destructive) { Task { await remove(share) } }
                    Button("复制") { UIPasteboard.general.string = Cloud.shared.shareURL(share) }.tint(.brand)
                }
                .contextMenu {
                    Button("复制链接", systemImage: "doc.on.doc") { UIPasteboard.general.string = Cloud.shared.shareURL(share) }
                    Button("取消分享", systemImage: "xmark", role: .destructive) { Task { await remove(share) } }
                }
            }
            if shares.isEmpty && error.isEmpty {
                Text("还没有分享过。在照片或文件上点「分享链接」。").foregroundStyle(.secondary)
            }
        }
        .navigationTitle("分享的链接")
        .refreshable { await Task { await load() }.value }
        .task { await load() }
    }

    private func detail(_ share: CloudShare) -> String {
        var parts: [String] = []
        if share.expired {
            parts.append("已过期")
        } else {
            parts.append(share.expiresAt.map { "\($0.formatted(date: .abbreviated, time: .omitted)) 失效" } ?? "永久有效")
        }
        if share.hasPassword { parts.append("有提取码") }
        parts.append("看过 \(share.views) 次")
        return parts.joined(separator: " · ")
    }

    private func load() async {
        do {
            shares = try await Cloud.shared.get("/api/shares", as: ShareList.self).items
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }

    private func remove(_ share: CloudShare) async {
        do {
            try await Cloud.shared.send("DELETE", "/api/shares/\(share.id)")
            shares.removeAll { $0.id == share.id }
        } catch {
            self.error = error.localizedDescription
        }
    }
}

struct ShareList: Decodable {
    let items: [CloudShare]
}

// 回收站：恢复，或者永久删除（从目录里拿掉；Telegram 里的数据还在，在「已永久删除的」里能找回或彻底删除）。
// 点「选择」多选（点一下勾一个，在勾选圈那一列上下划连着勾），一起恢复或永久删除
struct TrashView: View {
    @State private var items: [CloudItem] = []
    @State private var error = ""
    @State private var purging: CloudItem?
    @State private var editMode = EditMode.inactive
    @State private var selected = Set<String>()
    @State private var purgingSelected = false
    @State private var working = ""

    var body: some View {
        List(selection: $selected) {
            if !working.isEmpty { Label(working, systemImage: "hourglass").font(.footnote) }
            if !error.isEmpty { Text(error).foregroundStyle(.red) }
            ForEach(items) { item in
                HStack(spacing: 12) {
                    IconTile(symbol: FileTile.symbol(item), color: FileTile.color(item), size: 32, glyph: FileTile.glyph(item))
                    VStack(alignment: .leading, spacing: 2) {
                        Text(item.name).lineLimit(1).truncationMode(.middle)
                        Text(item.trashedAt.map { "\($0.formatted(.relative(presentation: .named)))删除" } ?? "")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                }
                .swipeActions {
                    Button("永久删除", role: .destructive) { purging = item }
                    Button("恢复") { Task { await restore(item) } }.tint(.green)
                }
            }
            if items.isEmpty && error.isEmpty {
                Text("回收站是空的").foregroundStyle(.secondary)
            }
            if !editMode.isEditing {
                Section {
                    NavigationLink { PurgedView() } label: { Label("已永久删除的", systemImage: "clock.arrow.circlepath") }
                } footer: {
                    Text("永久删除只是从目录里拿掉，在这里还能找回；要找不回来，在里面点「彻底删除」。")
                }
            }
        }
        .navigationTitle(editMode.isEditing ? (selected.isEmpty ? "选择项目" : "已选 \(selected.count) 项") : "回收站")
        .environment(\.editMode, $editMode)
        .toolbar {
            if !items.isEmpty || editMode.isEditing {
                Button(editMode.isEditing ? "完成" : "选择") {
                    withAnimation { editMode = editMode.isEditing ? .inactive : .active }
                    selected = []
                }
            }
        }
        .safeAreaInset(edge: .bottom) {
            if editMode.isEditing {
                HStack {
                    Button(selected.count == items.count && !items.isEmpty ? "全不选" : "全选") {
                        selected = selected.count == items.count ? [] : Set(items.map(\.id))
                    }
                    Spacer()
                    Button("恢复") { Task { await restoreSelected() } }
                    Spacer()
                    Button("永久删除", role: .destructive) { purgingSelected = true }
                }
                .disabled(!working.isEmpty)
                .padding(.horizontal, 20).padding(.vertical, 12)
                .background(.bar)
            }
        }
        .confirmationDialog("永久删除选中的 \(selected.count) 项？", isPresented: $purgingSelected, titleVisibility: .visible) {
            Button("永久删除", role: .destructive) { Task { await purgeSelected() } }
        } message: {
            Text("目录里就看不到了。Telegram 里的数据还留着，在「已永久删除的」里能找回。")
        }
        .refreshable { await Task { await load() }.value }
        .task { await load() }
        .confirmationDialog("永久删除「\(purging?.name ?? "")」？", isPresented: Binding(get: { purging != nil }, set: { if !$0 { purging = nil } }),
                            titleVisibility: .visible) {
            Button("永久删除", role: .destructive) {
                if let item = purging { Task { await purge(item) } }
            }
        } message: {
            Text("目录里就看不到了。Telegram 里的数据还留着，在「已永久删除的」里能找回。")
        }
    }

    private func load() async {
        do {
            items = try await Cloud.shared.get("/api/trash", as: ItemList.self).items
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }

    private func restore(_ item: CloudItem) async {
        do {
            try await Cloud.shared.send("POST", "/api/files/\(item.id)/restore")
            items.removeAll { $0.id == item.id }
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func restoreSelected() async {
        let picked = items.filter { selected.contains($0.id) }
        guard !picked.isEmpty else { return }
        var failed = 0
        working = "正在恢复…"
        await Cloud.eachLimit(picked) { item in
            (try? await Cloud.shared.send("POST", "/api/files/\(item.id)/restore")) != nil
        } progress: { item, ok in
            if ok { items.removeAll { $0.id == item.id } } else { failed += 1 }
        }
        working = ""
        error = failed > 0 ? "有 \(failed) 项没恢复（原处可能已有同名的，先改个名）" : ""
        selected = []
        editMode = .inactive
    }

    private func purgeSelected() async {
        let picked = items.filter { selected.contains($0.id) }
        guard !picked.isEmpty else { return }
        var done = 0
        working = "正在永久删除 0/\(picked.count)"
        await Cloud.eachLimit(picked, limit: 3) { item in
            (try? await Cloud.shared.send("DELETE", "/api/files/\(item.id)?permanent=1")) != nil
        } progress: { item, ok in
            if ok {
                done += 1
                items.removeAll { $0.id == item.id }
            }
            working = "正在永久删除 \(done)/\(picked.count)"
        }
        working = ""
        error = done < picked.count ? "有 \(picked.count - done) 项没删掉，稍后再试" : ""
        selected = []
        editMode = .inactive
    }

    private func purge(_ item: CloudItem) async {
        purging = nil
        do {
            try await Cloud.shared.send("DELETE", "/api/files/\(item.id)?permanent=1")
            items.removeAll { $0.id == item.id }
        } catch {
            self.error = error.localizedDescription
        }
    }
}

// 重复文件：内容完全一样的文件放一组，每组留一份，其他的可以左滑移进回收站
struct DuplicatesView: View {
    @State private var groups: [DuplicateGroup] = []
    @State private var extra: Int64 = 0
    @State private var loading = true
    @State private var error = ""
    @State private var removed = Set<String>()

    var body: some View {
        List {
            if !error.isEmpty { Text(error).foregroundStyle(.red) }
            if !loading {
                Text(groups.isEmpty ? "没有重复的文件" : "\(groups.count) 组重复，删掉多余的可以省 \(sizeText(extra))")
                    .font(.footnote).foregroundStyle(.secondary)
            }
            ForEach(groups) { group in
                Section("\(group.files.count) 份 · 每份 \(sizeText(group.size))") {
                    ForEach(group.files.filter { !removed.contains($0.id) }) { file in
                        HStack(spacing: 12) {
                            Thumb(item: file.item).frame(width: 40, height: 40).clipShape(RoundedRectangle(cornerRadius: 6))
                            VStack(alignment: .leading, spacing: 2) {
                                Text(file.item.name).lineLimit(1).truncationMode(.middle)
                                Text(file.path).font(.caption).foregroundStyle(.secondary).lineLimit(1).truncationMode(.head)
                            }
                        }
                        .swipeActions {
                            Button("移进回收站", role: .destructive) { Task { await remove(file) } }
                        }
                    }
                }
            }
        }
        .navigationTitle("重复文件")
        .overlay { if loading { ProgressView() } }
        .refreshable { await Task { await load() }.value }
        .task { await load() }
    }

    private func load() async {
        loading = true
        defer { loading = false }
        do {
            let list = try await Cloud.shared.get("/api/duplicates", as: DuplicateList.self)
            groups = list.groups
            extra = list.extraBytes
            removed = []
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }

    private func remove(_ file: DuplicateFile) async {
        do {
            try await Cloud.shared.trash(file.item)
            removed.insert(file.id)
        } catch {
            self.error = error.localizedDescription
        }
    }
}

struct DuplicateList: Decodable {
    let groups: [DuplicateGroup]
    let extraBytes: Int64

    enum CodingKeys: String, CodingKey {
        case groups
        case extraBytes = "extra_bytes"
    }
}

struct DuplicateGroup: Decodable, Identifiable {
    let sha256: String
    let size: Int64
    let files: [DuplicateFile]
    var id: String { sha256 }
}

// 服务端把文件的字段和 path 放在同一层
struct DuplicateFile: Decodable, Identifiable {
    let item: CloudItem
    let path: String
    var id: String { item.id }

    enum CodingKeys: String, CodingKey { case path }

    init(from decoder: Decoder) throws {
        item = try CloudItem(from: decoder)
        path = try decoder.container(keyedBy: CodingKeys.self).decodeIfPresent(String.self, forKey: .path) ?? ""
    }
}

// 释放手机空间：已经确认在云盘里的照片、视频，可以从手机上删掉（先进手机的「最近删除」，30 天内能找回）。
struct FreeSpaceView: View {
    @State private var olderThan = 30
    @State private var assets: [PHAsset] = []
    @State private var bytes: Int64 = 0
    @State private var checking = false
    @State private var message = ""

    var body: some View {
        List {
            Section {
                Picker("删多久以前的", selection: $olderThan) {
                    Text("30 天").tag(30)
                    Text("90 天").tag(90)
                    Text("1 年").tag(365)
                    Text("全部").tag(0)
                }
                .pickerStyle(.segmented)
            } footer: {
                Text("只删已经核对过、确实在云盘里的；收藏的照片不删。删掉的先进手机「照片」的「最近删除」，30 天内能找回。云盘里的不受影响。")
            }
            Section {
                if checking {
                    HStack { ProgressView(); Text("正在和云盘核对…") }
                } else {
                    LabeledContent("可以删", value: "\(assets.count) 项")
                    LabeledContent("大约能省", value: sizeText(bytes))
                    Button("从手机删除 \(assets.count) 项", role: .destructive) { Task { await delete() } }
                        .disabled(assets.isEmpty)
                }
                if !message.isEmpty { Text(message).font(.footnote) }
            }
        }
        .navigationTitle("释放手机空间")
        .task(id: olderThan) { await check() }
    }

    private func check() async {
        guard PHPhotoLibrary.authorizationStatus(for: .readWrite) == .authorized else {
            message = "需要「所有照片」权限，在「备份」页里打开。"
            return
        }
        checking = true
        defer { checking = false }
        let days = olderThan
        let found = await Task.detached(priority: .userInitiated) { () -> ([PHAsset], Int64) in
            await AutoBackup.shared.reconcileAll() // 先和云盘再核对一次
            let before = days == 0 ? Date.distantFuture : Date().addingTimeInterval(-Double(days) * 86400)
            let list = AutoBackup.shared.fullyBackedUp(before: before)
            var total: Int64 = 0
            for asset in list {
                for r in PHAssetResource.assetResources(for: asset) {
                    total += (r.value(forKey: "fileSize") as? Int64) ?? 0
                }
            }
            return (list, total)
        }.value
        assets = found.0
        bytes = found.1
    }

    // 系统会再弹一次确认
    private func delete() async {
        let list = assets
        do {
            try await PHPhotoLibrary.shared().performChanges {
                PHAssetChangeRequest.deleteAssets(list as NSArray)
            }
            message = "已删除 \(list.count) 项，在「照片 → 最近删除」里能找回。"
            await check()
        } catch {
            message = "没有删除：\(error.localizedDescription)"
        }
    }
}

// 白色的云，和文字间距小一点
private struct CloudLabelStyle: LabelStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(spacing: 6) {
            configuration.icon.foregroundStyle(.white).font(.title3)
            configuration.title
        }
    }
}

// 已永久删除的：目录里没有了，Telegram 里的数据还在。「找回」放回原来的文件夹；
// 「彻底删除」销毁文件密钥，频道里留下的数据从此谁也解不开，再也找不回来。
struct PurgedFile: Decodable, Identifiable {
    let id: String
    let name: String
    let path: String
    let size: Int64
    let mime: String
    let purgedAt: Date

    enum CodingKeys: String, CodingKey {
        case id, name, path, size, mime
        case purgedAt = "purged_at"
    }

    var symbol: String {
        mime.hasPrefix("image/") ? "photo.fill" : mime.hasPrefix("video/") ? "video.fill" : "doc.fill"
    }
}

struct PurgedList: Decodable {
    let items: [PurgedFile]
    let nextCursor: String?

    enum CodingKeys: String, CodingKey {
        case items
        case nextCursor = "next_cursor"
    }
}

struct ShredResult: Decodable {
    let shredded: Int
}

struct PurgedView: View {
    @State private var items: [PurgedFile] = []
    @State private var cursor: String?
    @State private var loaded = false
    @State private var error = ""
    @State private var notice = ""
    @State private var shredding: PurgedFile?
    @State private var shreddingAll = false
    @State private var working = false

    var body: some View {
        List {
            if !notice.isEmpty { Label(notice, systemImage: "checkmark.circle").font(.footnote) }
            if !error.isEmpty { Text(error).foregroundStyle(.red) }
            ForEach(items) { item in
                HStack(spacing: 12) {
                    IconTile(symbol: item.symbol, color: .fileOther, size: 32)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(item.name).lineLimit(1).truncationMode(.middle)
                        Text("\(item.purgedAt.formatted(.relative(presentation: .named)))删除 · \(sizeText(item.size)) · 原来在 \(item.path)")
                            .font(.caption).foregroundStyle(.secondary).lineLimit(1)
                    }
                }
                .swipeActions {
                    Button("彻底删除", role: .destructive) { shredding = item }
                    Button("找回") { Task { await restore(item) } }.tint(.green)
                }
                .contextMenu {
                    Button("找回", systemImage: "arrow.uturn.backward") { Task { await restore(item) } }
                    Button("彻底删除", systemImage: "flame", role: .destructive) { shredding = item }
                }
            }
            if cursor != nil {
                Button("更早的…") { Task { await load(more: true) } }
            }
            if loaded && items.isEmpty && error.isEmpty {
                Text("没有永久删除的文件").foregroundStyle(.secondary)
            }
            Section {
            } footer: {
                Text("左滑：找回放回原来的文件夹（文件夹也删了就放根目录）；彻底删除会销毁文件密钥，再也找不回来。")
            }
        }
        .navigationTitle("已永久删除的")
        .toolbar {
            if !items.isEmpty {
                Button("全部彻底删除", role: .destructive) { shreddingAll = true }.disabled(working)
            }
        }
        .refreshable { await Task { await load(more: false) }.value }
        .task { await load(more: false) }
        .confirmationDialog("彻底删除「\(shredding?.name ?? "")」？", isPresented: Binding(get: { shredding != nil }, set: { if !$0 { shredding = nil } }),
                            titleVisibility: .visible) {
            Button("彻底删除", role: .destructive) {
                if let item = shredding { Task { await shred(item) } }
            }
        } message: {
            Text("文件密钥会销毁，Telegram 里留下的数据再也解不开，找不回来了。")
        }
        .confirmationDialog("彻底删除全部已永久删除的文件？", isPresented: $shreddingAll, titleVisibility: .visible) {
            Button("全部彻底删除", role: .destructive) { Task { await shredAll() } }
        } message: {
            Text("文件密钥会销毁，Telegram 里留下的数据再也解不开，一个也找不回来了。")
        }
    }

    private func load(more: Bool) async {
        var path = "/api/purged?limit=100"
        if more, let cursor { path += "&cursor=\(cursor)" }
        do {
            let page = try await Cloud.shared.get(path, as: PurgedList.self)
            items = more ? items + page.items : page.items
            cursor = page.nextCursor
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
        loaded = true
    }

    private func restore(_ item: PurgedFile) async {
        do {
            try await Cloud.shared.send("POST", "/api/purged/\(item.id)/restore")
            items.removeAll { $0.id == item.id }
            notice = "已找回「\(item.name)」"
            error = ""
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func shred(_ item: PurgedFile) async {
        shredding = nil
        do {
            try await Cloud.shared.send("DELETE", "/api/purged/\(item.id)")
            items.removeAll { $0.id == item.id }
            notice = "已彻底删除「\(item.name)」"
            error = ""
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func shredAll() async {
        working = true
        defer { working = false }
        do {
            let res = try await Cloud.decoder.decode(ShredResult.self, from: Cloud.shared.send("DELETE", "/api/purged"))
            notice = "已彻底删除 \(res.shredded) 个文件"
            error = ""
            await load(more: false)
        } catch {
            self.error = error.localizedDescription
        }
    }
}
