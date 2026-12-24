import LocalAuthentication
import SwiftUI

// 「相簿」页：最上面一排「自动整理」（地图、自拍、截图……，按自动标签分，不用自己建）；下面是云盘「相册」下面的每个相册（手机上按相册备份的、网页上建的），加上「隐藏相册」和其他私密文件夹。
// 私密的封面打码，点开要先过 Face ID。
struct CloudAlbumsView: View {
    @ObservedObject private var cloud = Cloud.shared
    @State private var albums: [CloudItem] = []
    @State private var hidden: [CloudItem] = []
    @State private var error = ""
    @State private var unlocked = Set<String>()
    @State private var opened: CloudItem?
    @State private var tags: [TagCount] = []
    @State private var naming = false
    @State private var newName = ""

    // 「自动整理」里排的标签和先后；一张都没有的不显示
    private var auto: [TagCount] {
        ["自拍", "截图", "录屏", "视频", "微信"].compactMap { name in tags.first { $0.name == name } }
    }
    private var places: [TagCount] { tags.filter { $0.kind == "place" } }

    private let columns = [GridItem(.flexible(), spacing: 14), GridItem(.flexible(), spacing: 14)]

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 18) {
                    if !error.isEmpty { Text(error).font(.footnote).foregroundStyle(.red) }
                    if !auto.isEmpty || !places.isEmpty {
                        Text("自动整理").font(.title3.bold())
                        ScrollView(.horizontal, showsIndicators: false) {
                            HStack(alignment: .top, spacing: 12) {
                                if let first = places.first {
                                    NavigationLink(value: AppNav.Route.map) {
                                        TagCard(title: "地点", count: "\(places.count) 个地方", cover: first.cover, symbol: "map.fill")
                                    }
                                }
                                ForEach(auto) { t in
                                    NavigationLink(value: AppNav.Route.library(.tag(t.name))) {
                                        TagCard(title: t.name, count: t.countText, cover: t.cover, symbol: t.look.symbol)
                                    }
                                }
                            }
                            .buttonStyle(.plain)
                            .padding(.horizontal, 16)
                        }
                        .padding(.horizontal, -16)
                        if !albums.isEmpty { Text("我的相簿").font(.title3.bold()) }
                    }
                    if albums.isEmpty && hidden.isEmpty && error.isEmpty {
                        Text("还没有相簿。在「备份 → 备份哪些照片」里打开手机上的相册，就会在这里出现。")
                            .font(.callout).foregroundStyle(.secondary)
                    }
                    LazyVGrid(columns: columns, spacing: 18) {
                        ForEach(albums) { card($0) }
                    }
                    if !hidden.isEmpty {
                        Text("私密").font(.title3.bold())
                        LazyVGrid(columns: columns, spacing: 18) {
                            ForEach(hidden) { card($0) }
                        }
                    }
                }
                .padding(16)
            }
            .navigationTitle("相簿")
            .toolbar {
                ToolbarItem(placement: .topBarTrailing) { BackupPill() }
                ToolbarSpacer(.fixed, placement: .topBarTrailing)
                ToolbarItem(placement: .topBarTrailing) {
                    Button("新建相簿", systemImage: "plus") {
                        newName = ""
                        naming = true
                    }
                }
            }
            .alert("新建相簿", isPresented: $naming) {
                TextField("名字", text: $newName)
                Button("取消", role: .cancel) {}
                Button("好") { Task { await create() } }
            }
            .routes()
            .refreshable { await Task { await load(); await loadTags() }.value }
            .task { if albums.isEmpty { await load() } }
            .task { await loadTags() }
            .navigationDestination(item: $opened) { AlbumDetailView(album: $0) }
        }
    }

    private func isLocked(_ album: CloudItem) -> Bool {
        (album.isPrivate ?? false || album.name == "隐藏相册") && !unlocked.contains(album.id)
    }

    private func card(_ album: CloudItem) -> some View {
        Button {
            Task {
                if isLocked(album) {
                    guard await PrivateLock.unlock(reason: "查看「\(album.name)」") else { return }
                    unlocked.insert(album.id)
                }
                opened = album
            }
        } label: {
            VStack(alignment: .leading, spacing: 6) {
                Thumb(item: album)
                    .aspectRatio(1, contentMode: .fit)
                    .blur(radius: isLocked(album) ? 18 : 0)
                    .overlay {
                        if isLocked(album) { Image(systemName: "lock.fill").font(.title).foregroundStyle(.white) }
                    }
                    .clipShape(RoundedRectangle(cornerRadius: 10))
                Text(album.name).font(.subheadline.bold()).lineLimit(1)
                if let c = album.counts {
                    Text(countText(c)).font(.caption).foregroundStyle(.secondary)
                }
            }
        }
        .buttonStyle(.plain)
    }

    private func countText(_ c: CloudItem.Counts) -> String {
        var parts: [String] = []
        if c.photos > 0 { parts.append("\(c.photos) 张照片") }
        if c.videos > 0 { parts.append("\(c.videos) 个视频") }
        if c.others > 0 { parts.append("\(c.others) 个文件") }
        return parts.isEmpty ? "空" : parts.joined(separator: "，")
    }

    // 老云盘没有这个接口：不显示「自动整理」
    private func loadTags() async {
        if let t = try? await cloud.tags() { tags = t }
    }

    // 建在云盘「相册」下面
    private func create() async {
        let name = newName.trimmingCharacters(in: .whitespaces)
        guard !name.isEmpty else { return }
        do {
            var parent = try await cloud.rootFolder(named: "相册")
            if parent == nil {
                try await cloud.send("POST", "/api/folders", json: ["name": "相册"])
                parent = try await cloud.rootFolder(named: "相册")
            }
            guard let parent else { return }
            try await cloud.send("POST", "/api/folders", json: ["name": name, "parent_id": parent.id])
            await load()
        } catch {
            self.error = error.localizedDescription
        }
    }

    private func load() async {
        do {
            let root = try await cloud.children(of: nil)
            if let album = root.first(where: { $0.isFolder && $0.name == "相册" }) {
                albums = try await cloud.subfolders(of: album.id)
            } else {
                albums = []
            }
            hidden = root.filter { $0.isFolder && ($0.name == "隐藏相册" || ($0.isPrivate ?? false)) }
            error = ""
        } catch {
            if !error.isCancellation { self.error = error.localizedDescription }
        }
    }
}

struct AlbumDetailView: View {
    let album: CloudItem
    @StateObject private var feed: GalleryFeed

    init(album: CloudItem) {
        self.album = album
        _feed = StateObject(wrappedValue: GalleryFeed(folder: { album.id }))
    }

    var body: some View {
        FeedGallery(feed: feed, title: album.name, emptyText: "这个相簿是空的")
    }
}

// 私密内容：用这台手机的 Face ID / 密码确认是本人（没设密码的手机直接放行）
enum PrivateLock {
    @MainActor
    static func unlock(reason: String) async -> Bool {
        let context = LAContext()
        var error: NSError?
        guard context.canEvaluatePolicy(.deviceOwnerAuthentication, error: &error) else { return true }
        return (try? await context.evaluatePolicy(.deviceOwnerAuthentication, localizedReason: reason)) ?? false
    }
}
