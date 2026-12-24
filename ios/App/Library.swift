import SwiftUI

// 时间轴、自动标签、地图用的接口（服务端 internal/api/gallery.go），和照片网格分批取数据的 GalleryFeed。
// 云盘还是老版本时这些接口会 404：时间轴不显示，搜索页、地图提示要更新云盘，其他照常。

struct Timeline: Decodable {
    struct Month: Decodable, Identifiable, Hashable {
        let year: Int
        let month: Int
        let offset: Int // 这个月第一张在目录列表里是第几个
        let count: Int
        let cover: String?
        var id: Int { year * 100 + month }
        var title: String { "\(year)年\(month)月" }
    }

    let months: [Month] // 新的在前
    let photos: Int
    let videos: Int

    var summary: String {
        var parts: [String] = []
        if photos > 0 { parts.append("\(photos.formatted()) 张照片") }
        if videos > 0 { parts.append("\(videos.formatted()) 个视频") }
        return parts.joined(separator: " · ")
    }
}

struct TagCount: Decodable, Identifiable, Hashable {
    let name: String
    let kind: String // type | place | device | source
    let count: Int
    let cover: String?
    var id: String { kind + "/" + name }

    // 标签的图标和颜色（搜索页、相簿页「自动整理」）
    var look: (symbol: String, color: Color) { Self.look(name, kind) }

    static func look(_ name: String, _ kind: String) -> (symbol: String, color: Color) {
        if kind == "place" { return ("mappin.and.ellipse", .brand) }
        switch name {
        case "自拍": return ("person.crop.square", .filePhoto)
        case "照片": return ("photo.fill", .filePhoto)
        case "截图": return ("camera.viewfinder", .fileOther)
        case "视频": return ("video.fill", .fileVideo)
        case "录屏": return ("record.circle", .fileArchive)
        case "音频": return ("music.note", .fileAudio)
        case "微信": return ("message.fill", .fileAudio)
        case "压缩包": return ("doc.zipper", .fileArchive)
        case "安装包": return ("shippingbox.fill", .fileOther)
        case "表格": return ("tablecells.fill", .fileAudio)
        default: return kind == "device" ? ("iphone", .fileOther) : ("doc.text.fill", .fileDocument)
        }
    }

    // 数量的单位：照片、视频类用「张」「个」
    var countText: String {
        ["照片", "截图", "自拍"].contains(name) || kind == "place" || kind == "device" ? "\(count.formatted()) 张" : "\(count.formatted()) 个"
    }
}

struct PhotoMapResult: Decodable {
    struct Cluster: Decodable, Identifiable, Hashable {
        let lat: Double
        let lon: Double
        let count: Int
        let name: String
        let places: Int
        let cover: String
        let cells: String
        var id: String { cells }
        var title: String {
            if name.isEmpty { return "" }
            return places > 1 ? "\(name)等 \(places) 地" : name
        }
    }

    let clusters: [Cluster]
    let cell: Double
    let located: Int
    let unlocated: Int
    let places: Int
    let years: [Int]
}

struct FileInfo: Decodable {
    let tags: [CloudItem.Tag]
    let folder: String
}

// 「按标签看」「地图上点开一叠」「没有拍摄地的」：一种看法，标题 + 查询条件
struct LibraryFilter: Hashable {
    let title: String
    var query: [String: String]

    static func tag(_ name: String) -> LibraryFilter { LibraryFilter(title: name, query: ["tag": name]) }
    static func unlocated(year: Int?) -> LibraryFilter {
        LibraryFilter(title: "没有拍摄地", query: year.map { ["nogeo": "1", "year": String($0)] } ?? ["nogeo": "1"])
    }
    static func cluster(_ c: PhotoMapResult.Cluster, cell: Double, year: Int?) -> LibraryFilter {
        var q = ["cell": String(cell), "cells": c.cells]
        if let year { q["year"] = String(year) }
        return LibraryFilter(title: c.title.isEmpty ? "这里" : c.title, query: q)
    }
}

extension Cloud {
    // 拼查询串：只留 ASCII 字母数字，中文、空格、&、+ 都编码（+ 在服务端会被当成空格）
    static func query(_ params: [String: String]) -> String {
        let allowed = CharacterSet(charactersIn: "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~")
        return params.sorted { $0.key < $1.key }
            .map { "\($0.key)=\($0.value.addingPercentEncoding(withAllowedCharacters: allowed) ?? $0.value)" }
            .joined(separator: "&")
    }

    func timeline(of folder: String) async throws -> Timeline {
        try await get("/api/folders/\(folder)/timeline", as: Timeline.self)
    }

    func tags() async throws -> [TagCount] {
        struct Reply: Decodable { let items: [TagCount] }
        return try await get("/api/tags", as: Reply.self).items
    }

    func libraryPage(_ filter: LibraryFilter, offset: Int) async throws -> ItemPage {
        var q = filter.query
        q["offset"] = String(offset)
        q["limit"] = String(Self.pageSize)
        return try await get("/api/library?" + Self.query(q), as: ItemPage.self)
    }

    func photoMap(_ params: [String: String]) async throws -> PhotoMapResult {
        try await get("/api/map?" + Self.query(params), as: PhotoMapResult.self)
    }

    func info(of item: CloudItem) async throws -> FileInfo {
        try await get("/api/files/\(item.id)/info", as: FileInfo.self)
    }

    // 新接口在老云盘上是 404：说清楚要更新，不显示「HTTP 404」
    static func explain(_ error: Error) -> String {
        let text = error.localizedDescription
        return text.contains("404") ? "家里电脑上的云盘还是旧版，更新后才能用这个功能。" : text
    }
}

// 底栏切换，和从别处跳到「搜索」看一个标签（看大图时点标签）
@MainActor
final class AppNav: ObservableObject {
    static let shared = AppNav()

    enum Page: Hashable { case photos, albums, files, me, search }

    @Published var page = Page.photos
    @Published var searchPath: [Route] = []

    // 搜索页、相簿页往里推的页面
    enum Route: Hashable {
        case library(LibraryFilter)
        case photos(title: String, items: [CloudItem])
        case folder(CloudItem)
        case map
    }

    func open(_ filter: LibraryFilter) {
        searchPath = [.library(filter)]
        page = .search
    }
}

// 照片网格的数据：先取一批，滑到底再取下一批；跳到某个月时从那个月开始取，顶上可以再往新的取。
@MainActor
final class GalleryFeed: ObservableObject {
    @Published private(set) var items: [CloudItem] = []
    @Published private(set) var loading = false
    @Published private(set) var loaded = false
    @Published private(set) var next: Int?  // 下一批从第几个开始；nil = 取完了
    @Published private(set) var start = 0   // 现在这一段是从第几个开始的，0 = 最新的
    @Published private(set) var total: Int?
    @Published private(set) var timeline: Timeline?
    @Published var error = ""

    typealias Fetch = @MainActor (_ offset: Int, _ limit: Int) async throws -> ItemPage
    private let folder: (@MainActor () async throws -> String?)? // 返回 nil：还没有这个文件夹
    private var fetch: Fetch?
    private var loadTimeline: (@MainActor () async -> Timeline?)?
    private var version = 0
    var pageKey: String { "\(version)-\(next ?? -1)" }
    private var generation = 0 // 刷新、跳转后，之前没回来的请求作废

    // 一个文件夹（带时间轴）
    init(folder: @escaping @MainActor () async throws -> String?) {
        self.folder = folder
    }

    // 按标签、地点
    init(filter: LibraryFilter) {
        folder = nil
        fetch = { offset, _ in try await Cloud.shared.libraryPage(filter, offset: offset) }
    }

    func load() async { await load(from: 0, refresh: true) }

    // 跳到一个月：从它的第一张开始重新取
    func jump(to month: Timeline.Month) async { await load(from: month.offset, refresh: false) }

    private func load(from offset: Int, refresh: Bool) async {
        generation += 1
        let mine = generation
        loading = true
        defer { if mine == generation { loading = false } }
        do {
            if fetch == nil, let folder {
                guard let id = try await folder() else {
                    guard mine == generation else { return }
                    items = []
                    next = nil
                    loaded = true
                    error = ""
                    return
                }
                fetch = { offset, limit in try await Cloud.shared.childrenPage(of: id, offset: offset, limit: limit) }
                loadTimeline = { try? await Cloud.shared.timeline(of: id) }
            }
            guard let fetch else { return }
            let page = try await fetch(offset, Cloud.pageSize)
            guard mine == generation else { return }
            version += 1
            items = page.items
            next = page.next
            start = offset
            total = page.total
            loaded = true
            error = ""
        } catch {
            guard mine == generation else { return }
            if !error.isCancellation { self.error = Cloud.explain(error) }
        }
        if refresh, let loadTimeline, let t = await loadTimeline() { timeline = t }
    }

    func loadMore() async {
        guard let fetch, let at = next, !loading else { return }
        let mine = generation
        do {
            let page = try await fetch(at, Cloud.pageSize)
            guard mine == generation, next == at else { return } // 这期间刷新过了
            version += 1
            items = Cloud.merge(items, page.items)
            next = page.next
        } catch {
            if !error.isCancellation { self.error = Cloud.explain(error) }
        }
    }

    // 往新的方向取一批，接在前面
    func loadNewer() async {
        guard let fetch, start > 0, !loading else { return }
        let mine = generation
        let from = max(0, start - Cloud.pageSize)
        do {
            let page = try await fetch(from, start - from)
            guard mine == generation else { return }
            items = Cloud.merge(page.items, items)
            start = from
        } catch {
            if !error.isCancellation { self.error = Cloud.explain(error) }
        }
    }
}

// 按地址显示的缩略图（封面用）：和 Thumb 走同一个队列、同一份缓存
struct CoverImage: View {
    let path: String?
    @State private var image: UIImage?

    private var url: URL? { Cloud.shared.absolute(path) }

    var body: some View {
        Color.secondary.opacity(0.15)
            .overlay {
                if let image = image ?? url.flatMap({ ThumbLoader.shared.cached($0) }) {
                    Image(uiImage: image).resizable().scaledToFill()
                }
            }
            .clipped()
            .task(id: url) {
                image = nil
                guard let url else { return }
                image = await ThumbLoader.shared.load(url)
            }
    }
}

// 能横滑的小标签（文件类型、年份、搜索结果类型）
struct Chip: View {
    let title: String
    var symbol: String?
    var on = false

    var body: some View {
        HStack(spacing: 5) {
            if let symbol { Image(systemName: symbol).font(.caption) }
            Text(title)
        }
        .font(.subheadline.weight(.semibold))
        .lineLimit(1)
        .padding(.horizontal, 13).padding(.vertical, 7)
        .foregroundStyle(on ? Color.white : Color.primary)
        .background(on ? Color.brand : Color(UIColor.secondarySystemBackground), in: Capsule())
        .contentShape(Capsule())
    }
}
