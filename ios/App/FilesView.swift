import QuickLook
import SwiftUI
import UniformTypeIdentifiers

// 「文件」页：像「文件」App 一样一层层浏览云盘。顶上搜索整个云盘（名字、自动标签：拍摄地、设备、截图……，
// 结果下面写着在哪个文件夹、列出标签；在子文件夹里可以改成「只搜这里」），排序、按类型筛选；上传、下载的进度浮在底部；
// 右上角「＋」上传文件、新建文件夹（都放进当前文件夹）；文件右边有分享（直链）、下载（存到「文件」）两个按钮；
// 左滑删除，长按重命名、分享、存到「照片」「文件」。点「选择」多选：点一下勾一个，手指在左边勾选圈那一列上下划（或两指按住划）连着勾一片，
// 「全选」，再一起删除；删除后可以撤销。
struct FilesView: View {
    var body: some View {
        NavigationStack {
            FolderView(folder: nil)
        }
    }
}

struct FolderView: View {
    let folder: CloudItem?

    @State private var items: [CloudItem] = []
    @State private var loading = true
    @State private var next: Int? // 下一批从第几个开始；nil = 取完了
    @State private var error = ""
    @State private var query = ""
    @State private var found: [CloudItem]? // 全盘搜索的结果；nil = 没在搜或者还没搜完
    @State private var searchError = ""
    @State private var kind = FileKind.all
    @State private var onlyHere = false // 搜索范围：false 整个云盘，true 这个文件夹
    @AppStorage("files.sort") private var sort = Sort.time
    @State private var importing = false
    @State private var naming: Naming?
    @State private var newName = ""
    @State private var uploading = ""
    @State private var viewing: CloudItem?
    @State private var sharing: CloudItem?
    @State private var preview: URL?
    @State private var opened: CloudItem?
    @State private var progress: Double? // 下载进度，nil 时不显示进度条
    @State private var exporting: URL?   // 下载好、等用户在「存储到」里选位置的文件
    @State private var downloading: Task<Void, Never>?
    @State private var downloadingID: String? // 正在下载的文件，它的下载按钮变成进度环，点一下取消
    @State private var status = ""            // 下载进度、完成提示
    @State private var editMode = EditMode.inactive // 多选中
    @State private var selected = Set<String>()
    @State private var confirmDelete = false
    @State private var undo: [CloudItem] = []      // 刚移进回收站的，可以撤销
    @State private var deleting = ""

    enum Sort: String, CaseIterable, Identifiable {
        case time = "", name, size, type
        var id: String { rawValue }
        var title: String {
            switch self {
            case .time: return "最新在前"
            case .name: return "按名字"
            case .size: return "大的在前"
            case .type: return "按类型"
            }
        }
    }

    private var editing: Bool { editMode.isEditing }

    // 新建文件夹或重命名时弹出的输入框
    enum Naming: Identifiable {
        case newFolder
        case rename(CloudItem)
        var id: String {
            switch self {
            case .newFolder: return "new"
            case .rename(let item): return item.id
            }
        }
    }

    private var namingTitle: String {
        guard let naming else { return "" }
        if case .newFolder = naming { return "新建文件夹" }
        return "重命名"
    }

    private var searching: Bool { !query.trimmingCharacters(in: .whitespaces).isEmpty }

    // 搜索时是全盘搜索的结果，否则是这个文件夹的内容
    private var source: [CloudItem] { searching ? (found ?? []) : items }

    private var shown: [CloudItem] {
        source.filter { kind == .all || $0.isFolder || $0.kind == kind }
    }

    var body: some View {
        List(selection: $selected) {
            // 排序、类型：能横滑的小标签
            ScrollView(.horizontal, showsIndicators: false) {
                HStack(spacing: 8) {
                    if !searching {
                        Menu {
                            Picker("排序", selection: $sort) {
                                ForEach(Sort.allCases) { Text($0.title).tag($0) }
                            }
                        } label: {
                            Chip(title: sort.title, symbol: "arrow.up.arrow.down")
                        }
                    }
                    ForEach(FileKind.allCases) { k in
                        Button { withAnimation { kind = k } } label: { Chip(title: k.rawValue, on: kind == k) }
                    }
                }
                .buttonStyle(.plain)
                .padding(.horizontal, 16)
            }
            .listRowInsets(EdgeInsets(top: 4, leading: 0, bottom: 8, trailing: 0))
            .listRowSeparator(.hidden)
            .selectionDisabled()
            if !error.isEmpty {
                Text(error).font(.footnote).foregroundStyle(.red)
            }
            if searching && !searchError.isEmpty {
                Text(searchError).font(.footnote).foregroundStyle(.red)
            }
            ForEach(shown) { item in
                row(item)
                    .allowsHitTesting(!editing) // 多选时点一行是勾选，不打开
                    .swipeActions {
                        Button(role: .destructive) { Task { await remove(item) } } label: { Label("删除", systemImage: "trash") }
                        Button { sharing = item } label: { Label("分享", systemImage: "link") }.tint(.brand)
                    }
                    .contextMenu {
                        Button("重命名", systemImage: "pencil") {
                            newName = item.name
                            naming = .rename(item)
                        }
                        Button("分享链接", systemImage: "link") { sharing = item }
                        if !item.isFolder {
                            Section {
                                if item.isMedia {
                                    Button("存到「照片」", systemImage: "photo.badge.arrow.down") { startDownload(item, toPhotos: true) }
                                }
                                Button("存到「文件」", systemImage: "folder.badge.plus") { startDownload(item, toPhotos: false) }
                            }
                            .disabled(downloading != nil)
                        }
                        Button("移进回收站", systemImage: "trash", role: .destructive) { Task { await remove(item) } }
                    }
            }
            // 滑到底部：取下一批（加进来以后还在屏幕上就接着取）
            if next != nil && !searching {
                ProgressView().frame(maxWidth: .infinity).listRowSeparator(.hidden)
                    .task(id: "\(sort.rawValue)-\(items.count)") { await loadMore() }
            }
            if searching && found == nil && searchError.isEmpty {
                ProgressView().frame(maxWidth: .infinity).listRowSeparator(.hidden)
            } else if shown.isEmpty && !loading && (searching || next == nil) {
                Text(searching ? "没有找到「\(query)」" : "这里是空的。点右上角 ＋ 上传。")
                    .font(.callout).foregroundStyle(.secondary)
            }
        }
        .listStyle(.plain)
        .environment(\.editMode, $editMode)
        .safeAreaInset(edge: .bottom) {
            if editing {
                let ids = Set(shown.map(\.id))
                HStack {
                    Button(ids.isSubset(of: selected) && !ids.isEmpty ? "全不选" : "全选") {
                        selected = ids.isSubset(of: selected) ? [] : ids
                    }
                    Spacer()
                    Text(selected.isEmpty ? "点一行勾选" : "已选 \(selected.count) 项").font(.footnote).foregroundStyle(.secondary)
                    Spacer()
                    Button(role: .destructive) { confirmDelete = true } label: {
                        Label(selected.count > 1 ? "删除 \(selected.count) 项" : "删除", systemImage: "trash")
                    }
                    .disabled(selected.isEmpty || !deleting.isEmpty)
                }
                .padding(.horizontal, 20).padding(.vertical, 12)
                .background(.bar)
            } else {
                notice
            }
        }
        .confirmationDialog(deleteTitle, isPresented: $confirmDelete, titleVisibility: .visible) {
            Button("移进回收站", role: .destructive) { Task { await removeSelected() } }
        } message: {
            Text("删除后马上可以撤销；30 天内也可以在「我的 → 回收站」里恢复。")
        }
        .overlay { if loading && items.isEmpty { ProgressView() } }
        .searchable(text: $query, prompt: "搜索整个云盘：名字、地点、设备")
        .searchScopes($onlyHere, activation: .onSearchPresentation) {
            if folder != nil {
                Text("整个云盘").tag(false)
                Text("只搜这里").tag(true)
            }
        }
        .task(id: "\(onlyHere)\(query)") { await search() }
        .onChange(of: sort) { _, _ in Task { await load() } }
        .navigationTitle(folder?.name ?? "文件")
        .toolbar {
            if folder == nil && !editing {
                ToolbarItem(placement: .topBarTrailing) { BackupPill() }
                ToolbarSpacer(.fixed, placement: .topBarTrailing)
            }
            ToolbarItemGroup(placement: .topBarTrailing) {
                Menu {
                    Button("上传文件", systemImage: "doc.badge.plus") { importing = true }
                    Button("新建文件夹", systemImage: "folder.badge.plus") {
                        newName = ""
                        naming = .newFolder
                    }
                } label: {
                    Image(systemName: "plus")
                }
                if !items.isEmpty || editing {
                    Button(editing ? "完成" : "选择") {
                        withAnimation { editMode = editing ? .inactive : .active }
                        selected = []
                    }
                }
            }
        }
        .refreshable { await Task { await load() }.value }
        .task { await load() }
        .navigationDestination(item: $opened) { FolderView(folder: $0) }
        .fileImporter(isPresented: $importing, allowedContentTypes: [.item], allowsMultipleSelection: true) { result in
            if case .success(let urls) = result { Task { await upload(urls) } }
        }
        .alert(namingTitle, isPresented: Binding(get: { naming != nil }, set: { if !$0 { naming = nil } })) {
            TextField("名字", text: $newName)
            Button("取消", role: .cancel) { naming = nil }
            Button("好") { Task { await applyName() } }
        }
        .fullScreenCover(item: $viewing) { item in
            MediaViewer(items: shown.filter(\.isMedia), start: item) { gone in
                items.removeAll { $0.id == gone.id }
                found?.removeAll { $0.id == gone.id }
            }
        }
        .sheet(item: $sharing) { ShareLinkSheet(item: $0) }
        .quickLookPreview($preview)
        .fileMover(isPresented: Binding(get: { exporting != nil }, set: { if !$0 { cleanExport() } }), file: exporting) { result in
            switch result {
            case .success(let dest): flash("已存到「文件」：\(dest.deletingLastPathComponent().lastPathComponent)")
            case .failure(let error): self.error = error.localizedDescription
            }
            cleanExport()
        }
    }

    // 上传、下载、删除的进度和「撤销」：浮在底部，滑到哪都看得见，不把列表往下挤
    @ViewBuilder
    private var notice: some View {
        VStack(spacing: 8) {
            if !uploading.isEmpty {
                bubble { Label(uploading, systemImage: "arrow.up.circle").lineLimit(1) }
            }
            if let progress, !status.isEmpty {
                bubble {
                    VStack(spacing: 8) {
                        HStack {
                            Label(status, systemImage: "arrow.down.circle").lineLimit(1).truncationMode(.middle)
                            Spacer()
                            Button("取消") { downloading?.cancel() }.foregroundStyle(Color.brand)
                        }
                        ProgressView(value: progress).tint(.brand)
                    }
                }
            } else if !status.isEmpty {
                bubble { Label(status, systemImage: "checkmark.circle").lineLimit(1) }
            }
            if !deleting.isEmpty {
                bubble { Label(deleting, systemImage: "trash") }
            } else if !undo.isEmpty {
                bubble {
                    HStack {
                        Label("已移进回收站 \(undo.count) 项", systemImage: "trash")
                        Spacer()
                        Button("撤销") { Task { await restoreUndo() } }.foregroundStyle(Color.brand)
                    }
                }
                .task(id: undo.map(\.id)) {
                    try? await Task.sleep(for: .seconds(8))
                    if !Task.isCancelled { undo = [] }
                }
            }
        }
        .padding(.horizontal, 16)
    }

    private func bubble<Content: View>(@ViewBuilder _ content: () -> Content) -> some View {
        content()
            .font(.footnote.weight(.semibold))
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, 16).padding(.vertical, 12)
            .glassEffect(.regular, in: .rect(cornerRadius: 20))
            .padding(.bottom, 8)
    }

    // 一行：点名字打开；文件右边两个按钮，分享（生成直链）、下载（存到「文件」）。
    // 视频（有缩略图、不在隐藏相册里的）显示成一张大卡片：上面是铺满宽度的第一帧大图，下面一行名字和按钮
    @ViewBuilder
    private func row(_ item: CloudItem) -> some View {
        if item.isVideo && item.thumb != nil && !(item.isPrivate ?? false) {
            VStack(alignment: .leading, spacing: 8) {
                Button {
                    Task { await open(item) }
                } label: {
                    VideoCover(item: item)
                }
                .buttonStyle(.plain)
                line(item)
            }
            .padding(.vertical, 4)
        } else {
            line(item)
        }
    }

    private func line(_ item: CloudItem) -> some View {
        HStack(spacing: 12) {
            Button {
                Task { await open(item) }
            } label: {
                HStack(spacing: 12) {
                    if !(item.isVideo && item.thumb != nil && !(item.isPrivate ?? false)) { icon(item) }
                    VStack(alignment: .leading, spacing: 2) {
                        Text(item.name).lineLimit(1).truncationMode(.middle)
                        Text(detail(item)).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                        if searching, let path = item.path {
                            Text("在「\(onlyHere && !path.dropFirst().contains("/") ? "这个文件夹" : Self.parentPath(path))」").font(.caption).foregroundStyle(.secondary).lineLimit(1)
                        }
                        if searching, let tags = item.tags, !tags.isEmpty {
                            TagLine(tags: tags, query: query)
                        }
                    }
                    Spacer(minLength: 0)
                    if item.isPrivate ?? false {
                        Image(systemName: "lock.fill").font(.caption).foregroundStyle(.secondary)
                    }
                    if item.isFolder {
                        Image(systemName: "chevron.right").font(.caption).foregroundStyle(.tertiary)
                    }
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            if !item.isFolder {
                HStack(spacing: 8) {
                    Button { sharing = item } label: { RowAction(symbol: "link") }
                        .accessibilityLabel("分享直链")
                    Button {
                        if downloadingID == item.id { downloading?.cancel() } else { startDownload(item, toPhotos: false) }
                    } label: {
                        RowAction(symbol: downloadingID == item.id ? "xmark" : "arrow.down",
                                  progress: downloadingID == item.id ? progress : nil)
                    }
                    .accessibilityLabel(downloadingID == item.id ? "取消下载" : "下载到「文件」")
                    .disabled(downloading != nil && downloadingID != item.id)
                }
                .buttonStyle(RowActionPress())
            }
        }
    }

    @ViewBuilder
    private func icon(_ item: CloudItem) -> some View {
        if item.thumb != nil && !(item.isPrivate ?? false) {
            Thumb(item: item).frame(width: 40, height: 40).clipShape(RoundedRectangle(cornerRadius: 8))
        } else {
            IconTile(symbol: FileTile.symbol(item), color: FileTile.color(item), size: 40, glyph: FileTile.glyph(item))
        }
    }

    private func detail(_ item: CloudItem) -> String {
        if item.isFolder, let c = item.counts {
            return "\(c.photos + c.videos + c.others) 项"
        }
        if item.isFolder { return item.date.formatted(date: .abbreviated, time: .omitted) }
        // 右边有两个按钮，日期写短一点（今年的不写年份），一行放得下
        let sameYear = Calendar.current.isDate(item.date, equalTo: Date(), toGranularity: .year)
        let date = sameYear
            ? item.date.formatted(.dateTime.month(.defaultDigits).day().hour().minute())
            : item.date.formatted(.dateTime.year().month(.defaultDigits).day())
        return "\(sizeText(item.size)) · \(date)"
    }

    // MARK: 动作

    // 长按「存到「照片」」「存到「文件」」：先下载（显示进度、能取消），照片直接存进相册，
    // 其他交给系统的「存储到」让用户选文件夹（我的 iPhone、iCloud 云盘……）
    private func startDownload(_ item: CloudItem, toPhotos: Bool) {
        guard downloading == nil else { return }
        let total = sizeText(item.size)
        status = "正在下载 \(item.name)"
        progress = 0
        downloadingID = item.id
        downloading = Task {
            defer { downloading = nil; downloadingID = nil; progress = nil }
            do {
                if toPhotos {
                    try await MediaSaver.save(item) { p in
                        progress = p
                        status = "正在下载 \(item.name) · \(Int(p * 100))% / \(total)"
                    }
                    flash("已存到手机的「照片」")
                } else {
                    let file = try await Cloud.shared.download(item) { p in
                        progress = p
                        status = "正在下载 \(item.name) · \(Int(p * 100))% / \(total)"
                    }
                    status = ""
                    exporting = file
                }
            } catch {
                status = ""
                if !error.isCancellation { self.error = "\(item.name)：\(error.localizedDescription)" }
            }
        }
    }

    // 完成提示显示几秒后消失
    private func flash(_ text: String) {
        status = text
        Task {
            try? await Task.sleep(for: .seconds(3))
            if status == text { status = "" }
        }
    }

    // 「存储到」关掉后删掉临时目录（移走成功时已经不在了）
    private func cleanExport() {
        if let exporting { try? FileManager.default.removeItem(at: exporting.deletingLastPathComponent()) }
        exporting = nil
    }

    private func load() async {
        loading = true
        defer { loading = false }
        do {
            // 先取第一批显示，滑到底部再取下一批（见 loadMore）
            let page = try await Cloud.shared.childrenPage(of: folder?.id, offset: 0, sort: sort.rawValue)
            items = page.items
            next = page.next
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }

    // 全盘搜索（服务端按名字、自动标签、拍摄年月找，见 /api/search）。打字停下 0.3 秒再搜，改了关键词就取消上一次。
    // 私密文件夹里的不搜（和网页没解锁时一样）。
    private func search() async {
        let q = query.trimmingCharacters(in: .whitespaces)
        found = nil
        searchError = ""
        guard !q.isEmpty else { return }
        try? await Task.sleep(for: .milliseconds(300))
        guard !Task.isCancelled else { return }
        do {
            let res = try await Cloud.shared.search(q, folder: onlyHere ? folder?.id : nil)
            guard !Task.isCancelled else { return }
            found = res
        } catch {
            if !error.isCancellation { searchError = error.localizedDescription }
        }
    }

    // "/旅行/京都/a.jpg" → "旅行/京都"；在最上层的 → "全部文件"
    static func parentPath(_ path: String) -> String {
        var parts = path.split(separator: "/")
        parts.removeLast()
        return parts.isEmpty ? "全部文件" : parts.joined(separator: "/")
    }

    private func loadMore() async {
        guard let at = next else { return }
        let by = sort
        do {
            let page = try await Cloud.shared.childrenPage(of: folder?.id, offset: at, sort: by.rawValue)
            guard next == at, sort == by else { return } // 这期间刷新过了
            items = Cloud.merge(items, page.items)
            next = page.next
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }

    private func open(_ item: CloudItem) async {
        if item.isFolder {
            if item.isPrivate ?? false {
                guard await PrivateLock.unlock(reason: "打开「\(item.name)」") else { return }
            }
            opened = item
            return
        }
        if item.isMedia {
            viewing = item
            return
        }
        // 其他文件：下载到临时目录，用系统的快速查看打开（可以再分享、存到「文件」）
        do {
            uploading = "正在打开 \(item.name)…"
            defer { uploading = "" }
            preview = try await Cloud.shared.download(item) { uploading = "正在打开 \(item.name) · \(Int($0 * 100))%" }
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func upload(_ urls: [URL]) async {
        for (i, url) in urls.enumerated() {
            uploading = "正在上传 \(i + 1)/\(urls.count)：\(url.lastPathComponent)"
            let access = url.startAccessingSecurityScopedResource()
            defer { if access { url.stopAccessingSecurityScopedResource() } }
            do {
                try await Cloud.shared.upload(file: url, name: url.lastPathComponent, parent: folder?.id)
            } catch {
                self.error = "\(url.lastPathComponent)：\(error.localizedDescription)"
            }
        }
        uploading = ""
        await load()
    }

    private func applyName() async {
        let name = newName.trimmingCharacters(in: .whitespaces)
        let action = naming
        naming = nil
        guard !name.isEmpty, let action else { return }
        do {
            switch action {
            case .newFolder:
                var body: [String: Any] = ["name": name]
                if let folder { body["parent_id"] = folder.id }
                try await Cloud.shared.send("POST", "/api/folders", json: body)
            case .rename(let item):
                try await Cloud.shared.send("PATCH", "/api/files/\(item.id)", json: ["name": name])
            }
            await load()
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func remove(_ item: CloudItem) async {
        do {
            try await Cloud.shared.trash(item)
            items.removeAll { $0.id == item.id }
            found?.removeAll { $0.id == item.id }
            undo = [item]
        } catch {
            self.error = error.localizedDescription
        }
    }

    private var deleteTitle: String {
        let picked = source.filter { selected.contains($0.id) }
        let folders = picked.filter(\.isFolder).count
        return "把 \(picked.count) 项移进回收站？" + (folders > 0 ? "其中 \(folders) 个文件夹里的东西会一起移进去。" : "")
    }

    // 选中的一起移进回收站（每次最多 4 个请求）
    private func removeSelected() async {
        let picked = source.filter { selected.contains($0.id) }
        var done: [CloudItem] = []
        deleting = "正在删除 0/\(picked.count)"
        await Cloud.eachLimit(picked) { item in
            (try? await Cloud.shared.trash(item)) != nil
        } progress: { item, ok in
            if ok {
                done.append(item)
                items.removeAll { $0.id == item.id }
                found?.removeAll { $0.id == item.id }
            }
            deleting = "正在删除 \(done.count)/\(picked.count)"
        }
        deleting = ""
        if done.count < picked.count { error = "有 \(picked.count - done.count) 项没删掉，稍后再试" }
        selected = []
        editMode = .inactive
        undo = done
    }

    // 撤销：放回原处
    private func restoreUndo() async {
        let list = undo
        undo = []
        await Cloud.eachLimit(list) { item in
            (try? await Cloud.shared.send("POST", "/api/files/\(item.id)/restore")) != nil
        } progress: { _, _ in }
        await load()
    }
}

// 文件页里视频的大预览图：16:9 铺满一行宽，先用小缩略图垫着，服务端截的第一帧大图（最长边 1600）到了换上；
// 中间一个播放键，右下角时长
private struct VideoCover: View {
    let item: CloudItem
    @State private var image: UIImage?
    @State private var small: UIImage?

    private var url: URL? { Cloud.shared.absolute(item.thumb.map { $0 + "&size=large" }) }
    private var smallURL: URL? { Cloud.shared.absolute(item.thumb) }

    var body: some View {
        Color.black
            .aspectRatio(16 / 9, contentMode: .fit)
            .overlay {
                if let image = image ?? url.flatMap({ ThumbLoader.shared.cached($0) }) {
                    Image(uiImage: image).resizable().scaledToFill()
                } else if let small = small ?? smallURL.flatMap({ ThumbLoader.shared.cached($0) }) {
                    Image(uiImage: small).resizable().scaledToFill().blur(radius: 8) // 小图放大会糊，先模糊垫着
                } else {
                    ProgressView().tint(.white)
                }
            }
            .clipped()
            .overlay {
                Image(systemName: "play.fill")
                    .font(.system(size: 22, weight: .bold))
                    .foregroundStyle(.white)
                    .frame(width: 52, height: 52)
                    .background(.black.opacity(0.45), in: Circle())
            }
            .overlay(alignment: .bottomTrailing) {
                if let d = item.duration, d > 0 {
                    Text(Duration.seconds(d).formatted(.time(pattern: d >= 3600 ? .hourMinuteSecond : .minuteSecond)))
                        .font(.caption.bold().monospacedDigit())
                        .foregroundStyle(.white)
                        .padding(.horizontal, 6).padding(.vertical, 3)
                        .background(.black.opacity(0.55), in: Capsule())
                        .padding(8)
                }
            }
            .clipShape(RoundedRectangle(cornerRadius: 12))
            .contentShape(Rectangle())
            // 滑出屏幕时系统取消：还没下的就不下了
            .task(id: url) {
                guard let url, image == nil else { return }
                if let smallURL, ThumbLoader.shared.cached(smallURL) == nil { small = await ThumbLoader.shared.load(smallURL) }
                image = await ThumbLoader.shared.load(url)
            }
    }
}

// 文件行右边的小圆按钮：和顶上的返回、＋按钮一个样子，浅橙底（深色模式是深橙棕）配品牌橙图标；
// 下载中外圈画进度环
private struct RowAction: View {
    let symbol: String
    var progress: Double?

    @Environment(\.isEnabled) private var enabled

    var body: some View {
        Image(systemName: symbol)
            .font(.system(size: 13, weight: .bold))
            .foregroundStyle(Color.brand)
            .frame(width: 32, height: 32)
            .background(Circle().fill(Color.folderTile))
            .overlay {
                if let progress {
                    Circle().trim(from: 0, to: max(0.02, progress))
                        .stroke(Color.brand, style: StrokeStyle(lineWidth: 2.5, lineCap: .round))
                        .rotationEffect(.degrees(-90))
                        .padding(1.25)
                        .animation(.linear(duration: 0.2), value: progress)
                }
            }
            .opacity(enabled ? 1 : 0.4)
            .contentShape(Circle())
    }
}

private struct RowActionPress: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .scaleEffect(configuration.isPressed ? 0.88 : 1)
            .animation(.spring(duration: 0.2), value: configuration.isPressed)
    }
}

// 搜索结果里的一行标签（拍摄地、设备、截图……）：和搜索词对上的排前面、标成品牌色，说明为什么搜到
struct TagLine: View {
    let tags: [CloudItem.Tag]
    let query: String

    private var words: [String] { query.lowercased().split(separator: " ").map(String.init) }
    private func hit(_ tag: CloudItem.Tag) -> Bool { words.contains { tag.name.lowercased().contains($0) } }

    var body: some View {
        let sorted = tags.filter(hit) + tags.filter { !hit($0) }
        HStack(spacing: 4) {
            ForEach(Array(sorted.prefix(5)), id: \.self) { tag in
                Text(tag.name)
                    .font(.caption2.weight(hit(tag) ? .semibold : .regular))
                    .padding(.horizontal, 6).padding(.vertical, 1)
                    .background(hit(tag) ? Color.brand.opacity(0.18) : Color.secondary.opacity(0.12), in: Capsule())
                    .foregroundStyle(hit(tag) ? Color.primary : Color.secondary)
                    .lineLimit(1)
            }
        }
    }
}
