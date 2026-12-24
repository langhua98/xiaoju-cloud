import QuickLook
import SwiftUI

// 「搜索」页（底栏右边的放大镜）：搜整个云盘的名字、自动标签、拍摄年月，多个词用空格隔开。
// 没打字时：最近搜过的，按地点、类型、设备直接点进去。标签都来自文件自带的信息，不识别图片内容；私密文件夹里的不算。
struct SearchView: View {
    @ObservedObject private var nav = AppNav.shared
    @State private var query = ""
    @State private var found: [CloudItem]? // nil = 没在搜或者还没搜完
    @State private var error = ""
    @State private var tags: [TagCount] = []
    @State private var tagError = ""
    @AppStorage("search.recent") private var recentRaw = "" // 最近搜过的，一行一个
    @State private var show = Show.all
    @State private var viewing: CloudItem?

    enum Show: String, CaseIterable, Identifiable {
        case all = "全部", photo = "照片", video = "视频", file = "文件"
        var id: String { rawValue }
    }

    private var word: String { query.trimmingCharacters(in: .whitespaces) }
    private var recent: [String] { recentRaw.split(separator: "\n").map(String.init) }

    var body: some View {
        NavigationStack(path: $nav.searchPath) {
            ScrollView {
                if word.isEmpty { browse } else { results }
            }
            .navigationTitle(word.isEmpty ? "搜索" : "“\(word)”")
            .searchable(text: $query, prompt: "文件名、地点、设备、年月…")
            .onSubmit(of: .search) { remember(word) }
            .task(id: query) { await search() }
            .task { await loadTags() }
            .refreshable { await Task { await loadTags(); await search() }.value }
            .routes()
            .fullScreenCover(item: $viewing) { item in
                MediaViewer(items: media, start: item) { gone in found?.removeAll { $0.id == gone.id } }
            }
        }
    }

    // MARK: 没打字时

    private func of(_ kinds: String...) -> [TagCount] { tags.filter { kinds.contains($0.kind) } }

    private var browse: some View {
        VStack(alignment: .leading, spacing: 14) {
            if !recent.isEmpty {
                HStack {
                    Text("最近搜索").font(.subheadline.weight(.semibold)).foregroundStyle(.secondary)
                    Spacer()
                    Button("清空") { recentRaw = "" }.font(.subheadline)
                }
                .padding(.horizontal, 16)
                strip(spacing: 8) {
                    ForEach(recent, id: \.self) { w in
                        Button { query = w } label: { Chip(title: w, symbol: "clock") }
                    }
                }
            }
            if !tagError.isEmpty {
                Text(tagError).font(.footnote).foregroundStyle(.secondary).padding(.horizontal, 16)
            }
            let places = of("place")
            if !places.isEmpty {
                HStack(alignment: .firstTextBaseline) {
                    Text("地点").font(.title3.bold())
                    Spacer()
                    NavigationLink("在地图上看", value: AppNav.Route.map).font(.subheadline.weight(.semibold))
                }
                .padding(.horizontal, 16)
                strip(spacing: 12) {
                    ForEach(places.prefix(20)) { t in
                        NavigationLink(value: AppNav.Route.library(.tag(t.name))) {
                            TagCard(title: t.name, count: t.countText, cover: t.cover, symbol: nil)
                        }
                    }
                }
            }
            // 自拍算在「类型」里（服务端记在设备下面：前置镜头）
            let kinds = tags.filter { $0.kind == "type" || $0.kind == "source" || $0.name == "自拍" }
            if !kinds.isEmpty {
                Text("类型").font(.title3.bold()).padding(.horizontal, 16)
                LazyVGrid(columns: [GridItem(.flexible(), spacing: 8), GridItem(.flexible(), spacing: 8)], spacing: 8) {
                    ForEach(kinds) { t in
                        NavigationLink(value: AppNav.Route.library(.tag(t.name))) { kindCell(t) }
                    }
                }
                .buttonStyle(.plain)
                .padding(.horizontal, 16)
            }
            let devices = of("device").filter { $0.name != "自拍" }
            if !devices.isEmpty {
                Text("设备").font(.title3.bold()).padding(.horizontal, 16)
                strip(spacing: 8) {
                    ForEach(devices) { t in
                        NavigationLink(value: AppNav.Route.library(.tag(t.name))) {
                            Chip(title: t.name, symbol: t.name.localizedCaseInsensitiveContains("iphone") ? "iphone" : "camera")
                        }
                    }
                }
            }
        }
        .padding(.vertical, 12)
    }

    private func strip<Content: View>(spacing: CGFloat, @ViewBuilder _ content: () -> Content) -> some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(alignment: .top, spacing: spacing) { content() }.buttonStyle(.plain).padding(.horizontal, 16)
        }
    }

    private func kindCell(_ t: TagCount) -> some View {
        HStack(spacing: 10) {
            IconTile(symbol: t.look.symbol, color: t.look.color, size: 34)
            VStack(alignment: .leading, spacing: 0) {
                Text(t.name).font(.subheadline.bold())
                Text(t.countText).font(.caption).foregroundStyle(.secondary)
            }
            Spacer(minLength: 0)
        }
        .padding(10)
        .background(Color(UIColor.secondarySystemBackground), in: RoundedRectangle(cornerRadius: 14, style: .continuous))
        .contentShape(Rectangle())
    }

    // MARK: 搜索结果：照片、视频用格子，其他文件用列表

    private var photos: [CloudItem] { (found ?? []).filter { $0.isMedia && !$0.isVideo } }
    private var videos: [CloudItem] { (found ?? []).filter { $0.isMedia && $0.isVideo } }
    private var files: [CloudItem] { (found ?? []).filter { !$0.isMedia } }
    private var media: [CloudItem] {
        switch show {
        case .all: return (found ?? []).filter(\.isMedia)
        case .photo: return photos
        case .video: return videos
        case .file: return []
        }
    }

    private func count(_ s: Show) -> Int {
        switch s {
        case .all: return found?.count ?? 0
        case .photo: return photos.count
        case .video: return videos.count
        case .file: return files.count
        }
    }

    @ViewBuilder
    private var results: some View {
        if !error.isEmpty {
            Text(error).font(.callout).foregroundStyle(.red).padding(40)
        } else if let found {
            if found.isEmpty {
                ContentUnavailableView("没有找到「\(word)」", systemImage: "magnifyingglass", description: Text("换个词试试：文件名、城市、手机型号，或者“2025年10月”。"))
                    .padding(.top, 40)
            } else {
                VStack(alignment: .leading, spacing: 14) {
                    strip(spacing: 8) {
                        ForEach(Show.allCases.filter { $0 == .all || count($0) > 0 }) { s in
                            Button { show = s } label: { Chip(title: s == .all ? "全部" : "\(s.rawValue) \(count(s))", on: show == s) }
                        }
                    }
                    if found.count >= Cloud.searchLimit {
                        Text("只列出最前面的 \(Cloud.searchLimit) 个，多打一个词能缩小范围。").font(.footnote).foregroundStyle(.secondary).padding(.horizontal, 16)
                    }
                    if !media.isEmpty { mediaGrid }
                    if show == .all || show == .file, !files.isEmpty {
                        if !media.isEmpty { Text("文件").font(.title3.bold()).padding(.horizontal, 16) }
                        LazyVStack(spacing: 0) {
                            ForEach(files) { item in
                                ResultRow(item: item, query: word) { self.found?.removeAll { $0.id == item.id } }
                                Divider().padding(.leading, 68)
                            }
                        }
                    }
                }
                .padding(.vertical, 12)
            }
        } else {
            ProgressView().padding(60)
        }
    }

    private var mediaGrid: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .firstTextBaseline) {
                Text(show == .video ? "视频" : show == .photo ? "照片" : "照片和视频").font(.title3.bold())
                Spacer()
                NavigationLink("查看全部 \(media.count)", value: AppNav.Route.photos(title: word, items: media))
                    .font(.subheadline.weight(.semibold))
                    .simultaneousGesture(TapGesture().onEnded { remember(word) })
            }
            LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 2), count: 4), spacing: 2) {
                // 「全部」里只放两行，免得文件被挤到很下面
                ForEach(show == .all && !files.isEmpty ? Array(media.prefix(8)) : media) { item in
                    Button {
                        remember(word)
                        viewing = item
                    } label: {
                        Thumb(item: item).aspectRatio(1, contentMode: .fit)
                    }
                    .buttonStyle(.plain)
                }
            }
            .clipShape(RoundedRectangle(cornerRadius: 12, style: .continuous))
        }
        .padding(.horizontal, 16)
    }

    // MARK: 数据

    private func remember(_ w: String) {
        guard !w.isEmpty else { return }
        recentRaw = ([w] + recent.filter { $0 != w }).prefix(8).joined(separator: "\n")
    }

    private func loadTags() async {
        do {
            tags = try await Cloud.shared.tags()
            tagError = ""
        } catch {
            if !error.isCancellation { tagError = Cloud.explain(error) }
        }
    }

    // 打字停下 0.3 秒再搜，改了关键词就取消上一次
    private func search() async {
        let q = word
        found = nil
        error = ""
        guard !q.isEmpty else {
            show = .all
            return
        }
        try? await Task.sleep(for: .milliseconds(300))
        guard !Task.isCancelled else { return }
        do {
            let res = try await Cloud.shared.search(q)
            guard !Task.isCancelled else { return }
            found = res
            if count(show) == 0 { show = .all }
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }
}

// 自动整理、地点的小封面卡
struct TagCard: View {
    let title: String
    let count: String
    let cover: String?
    let symbol: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            CoverImage(path: cover)
                .frame(width: 116, height: 116)
                .overlay(alignment: .bottomLeading) {
                    if let symbol {
                        Image(systemName: symbol).font(.system(size: 14, weight: .semibold)).foregroundStyle(Color.brand)
                            .frame(width: 30, height: 30)
                            .background(.white.opacity(0.9), in: RoundedRectangle(cornerRadius: 9, style: .continuous))
                            .padding(8)
                    }
                }
                .clipShape(RoundedRectangle(cornerRadius: 16, style: .continuous))
                .padding(.bottom, 4)
            Text(title).font(.subheadline.bold()).lineLimit(1)
            Text(count).font(.caption).foregroundStyle(.secondary).lineLimit(1)
        }
        .frame(width: 116, alignment: .leading)
        .contentShape(Rectangle())
    }
}

// 搜索结果、按标签看里的一行文件：点开预览（文件夹点进去），「···」里分享、存到手机、删除。
// query 非空时标出对上的名字和标签
struct ResultRow: View {
    let item: CloudItem
    var query = ""
    let onDelete: () -> Void

    @State private var sharing: CloudItem?
    @State private var preview: URL?
    @State private var exporting: URL?
    @State private var note = ""
    @State private var confirmDelete = false

    // 名字里和搜索词对上的字标成橙色
    private var name: AttributedString {
        var s = AttributedString(item.name)
        for w in query.split(separator: " ") {
            if let r = s.range(of: String(w), options: .caseInsensitive) { s[r].foregroundColor = .brand }
        }
        return s
    }

    private var detail: String {
        var parts = item.isFolder ? ["文件夹"] : [sizeText(item.size), item.date.formatted(.dateTime.year().month(.defaultDigits).day())]
        if let path = item.path { parts.append("在「\(FolderView.parentPath(path))」") }
        return parts.joined(separator: " · ")
    }

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            // 全盘搜索不含私密文件夹，点进文件夹不用再过 Face ID
            Group {
                if item.isFolder {
                    NavigationLink(value: AppNav.Route.folder(item)) { label }
                } else {
                    Button { Task { await download { preview = $0 } } } label: { label }
                }
            }
            .buttonStyle(.plain)
            Menu {
                Button("分享链接", systemImage: "link") { sharing = item }
                if !item.isFolder {
                    Button("存到「文件」", systemImage: "folder.badge.plus") { Task { await download { exporting = $0 } } }
                }
                Button("移进回收站", systemImage: "trash", role: .destructive) { confirmDelete = true }
            } label: {
                Image(systemName: "ellipsis").font(.system(size: 13, weight: .bold)).foregroundStyle(Color.brand)
                    .frame(width: 32, height: 32).background(Circle().fill(Color.folderTile))
            }
            .accessibilityLabel("更多")
        }
        .padding(.horizontal, 16).padding(.vertical, 10)
        .sheet(item: $sharing) { ShareLinkSheet(item: $0) }
        .quickLookPreview($preview)
        .fileMover(isPresented: Binding(get: { exporting != nil }, set: { if !$0 { cleanExport() } }), file: exporting) { _ in cleanExport() }
        .confirmationDialog("把「\(item.name)」移进回收站？", isPresented: $confirmDelete, titleVisibility: .visible) {
            Button("移进回收站", role: .destructive) {
                Task {
                    do {
                        try await Cloud.shared.trash(item)
                        onDelete()
                    } catch { note = error.localizedDescription }
                }
            }
        } message: {
            Text("30 天内可以在「我的 → 回收站」里恢复。")
        }
    }

    private var label: some View {
        HStack(alignment: .top, spacing: 12) {
            IconTile(symbol: FileTile.symbol(item), color: FileTile.color(item), size: 40, glyph: FileTile.glyph(item))
            VStack(alignment: .leading, spacing: 3) {
                Text(name).lineLimit(1).truncationMode(.middle)
                Text(note.isEmpty ? detail : note).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                if let tags = item.tags, !tags.isEmpty { TagLine(tags: tags, query: query) }
            }
            Spacer(minLength: 0)
        }
        .contentShape(Rectangle())
    }

    private func download(_ then: (URL) -> Void) async {
        do {
            note = "正在下载…"
            let file = try await Cloud.shared.download(item) { note = "正在下载 \(Int($0 * 100))%" }
            note = ""
            then(file)
        } catch {
            note = error.isCancellation ? "" : error.localizedDescription
        }
    }

    private func cleanExport() {
        if let exporting { try? FileManager.default.removeItem(at: exporting.deletingLastPathComponent()) }
        exporting = nil
    }
}

// 一个标签（或没有拍摄地的）下面的全部文件：照片、视频是网格，PDF 这类是列表；两种都有时顶上切换
struct LibraryView: View {
    let filter: LibraryFilter
    @StateObject private var feed: GalleryFeed
    @State private var showFiles = false
    @State private var gone = Set<String>()

    init(filter: LibraryFilter) {
        self.filter = filter
        _feed = StateObject(wrappedValue: GalleryFeed(filter: filter))
    }

    private var files: [CloudItem] { feed.items.filter { !$0.isMedia && !gone.contains($0.id) } }
    private var hasMedia: Bool { feed.items.contains(where: \.isMedia) }

    var body: some View {
        Group {
            if !files.isEmpty && (showFiles || !hasMedia) {
                ScrollView {
                    LazyVStack(spacing: 0) {
                        ForEach(files) { item in
                            ResultRow(item: item) { gone.insert(item.id) }
                            Divider().padding(.leading, 68)
                        }
                        if feed.next != nil {
                            ProgressView().padding(20).task(id: feed.pageKey) { await feed.loadMore() }
                        }
                    }
                }
                .refreshable { await Task { await feed.load() }.value }
                .navigationTitle(filter.title)
                .navigationSubtitle(feed.total.map { "\($0.formatted()) 项" } ?? "")
            } else {
                FeedGallery(feed: feed, title: filter.title, emptyText: "这里还没有东西")
            }
        }
        .safeAreaInset(edge: .top) {
            if hasMedia && !files.isEmpty {
                Picker("看什么", selection: $showFiles) {
                    Text("照片和视频").tag(false)
                    Text("文件").tag(true)
                }
                .pickerStyle(.segmented).padding(.horizontal, 16).padding(.bottom, 6)
            }
        }
    }
}

extension View {
    // 搜索页、相簿页共用的页面跳转
    func routes() -> some View {
        navigationDestination(for: AppNav.Route.self) { route in
            switch route {
            case .library(let filter): LibraryView(filter: filter)
            case .photos(let title, let items): FixedGallery(title: title, items: items)
            case .folder(let item): FolderView(folder: item)
            case .map: PhotoMapView()
            }
        }
    }
}

// 搜索结果「查看全部」：就是搜到的这些，不再取
private struct FixedGallery: View {
    let title: String
    let items: [CloudItem]

    var body: some View {
        MediaGallery(items: items, title: title, emptyText: "", reload: {}, total: items.count)
    }
}
