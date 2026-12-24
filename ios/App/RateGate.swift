import SwiftUI
import UIKit

// 服务端在 Hugging Face 上，Hugging Face 的门口按 IP 限流：一段时间里请求太多，就回 429（不经过我们的服务端）。
// 照片网格一屏几十上百张缩略图，快速往下滑几屏就是几千个请求，手机这个 IP 被限住后，文件列表等别的请求也一起 429。
// 所以：
//   - 被限流时所有请求一起停一会儿（按 Retry-After，没有就从 5 秒起翻倍），停完再接着发，不是马上报错；
//   - 缩略图同时最多下几张，滑过去没显示的就不发了（以前每个格子一出现就发）。
actor RateGate {
    static let shared = RateGate()

    private var until = Date.distantPast
    private var strikes = 0 // 连续被限几次：等的时间翻倍
    private var lastHit = Date.distantPast

    // 正在被限流时等到能发
    func wait() async throws {
        while true {
            let left = until.timeIntervalSinceNow
            if left <= 0 { return }
            try await Task.sleep(for: .seconds(left))
        }
    }

    // 收到 429：记下要停多久（返回要等的秒数）
    @discardableResult
    func limited(retryAfter: String?) -> TimeInterval {
        let now = Date()
        if now.timeIntervalSince(lastHit) > 120 { strikes = 0 }
        lastHit = now
        strikes += 1
        let fallback = min(5 * pow(2, Double(strikes - 1)), 60)
        let wait = retryAfter.flatMap { Double($0) }.map { min(max($0, 1), 120) } ?? fallback
        until = max(until, now.addingTimeInterval(wait))
        return wait
    }

    // 有一个请求成功了：不再翻倍
    func ok() {
        strikes = 0
    }

    // 缩略图同时下载的个数
    private let thumbSlots = 6
    private var thumbBusy = 0
    private var thumbWaiters: [CheckedContinuation<Void, Never>] = []

    func takeThumbSlot() async {
        if thumbBusy < thumbSlots {
            thumbBusy += 1
            return
        }
        await withCheckedContinuation { thumbWaiters.append($0) }
    }

    func giveThumbSlot() {
        if thumbWaiters.isEmpty {
            thumbBusy -= 1
        } else {
            thumbWaiters.removeFirst().resume()
        }
    }
}

// 缩略图：服务端给的签名地址（/thumb/{id}?exp=..&sig=..，6–12 小时有效）。
// 地址里的过期时间每 6 小时变一次，按地址缓存的话，过了 6 小时就全部当新图重下（家里电脑往外送数据只有几 Mbps，一屏要等好几秒）。
// 同一个文件的缩略图永远不变，所以按「文件 ID + 大小」存：内存里留一份，磁盘上（Caches/thumbs）存一份，看过的以后都不用再下。
// 格子滑出屏幕时还没轮到的就取消，不发请求；被限流时等一会儿再下，不显示成坏图。
@MainActor
final class ThumbLoader {
    static let shared = ThumbLoader()

    private let memory: NSCache<NSString, UIImage> = {
        let c = NSCache<NSString, UIImage>()
        c.countLimit = 600
        return c
    }()

    private let disk = ThumbDisk()

    // 缓存的键：/thumb/{id} 加上 size（large 是视频的大图），不含会变的 exp、sig
    nonisolated static func key(_ url: URL) -> String {
        let parts = URLComponents(url: url, resolvingAgainstBaseURL: true)
        let size = parts?.queryItems?.first { $0.name == "size" }?.value
        let id = url.lastPathComponent
        return size.map { "\(id)-\($0)" } ?? id
    }

    func cached(_ url: URL) -> UIImage? { memory.object(forKey: Self.key(url) as NSString) }

    // 自己点「退出登录」时清掉（登录过期被退出时不清，重新登录还能用）
    func forgetAll() {
        memory.removeAllObjects()
        Task { await disk.removeAll() }
    }

    func load(_ url: URL) async -> UIImage? {
        let key = Self.key(url)
        if let hit = memory.object(forKey: key as NSString) { return hit }
        // 磁盘上有就不用排队，也不算请求
        if let image = await disk.read(key) {
            memory.setObject(image, forKey: key as NSString)
            return image
        }
        await RateGate.shared.takeThumbSlot()
        defer { Task { await RateGate.shared.giveThumbSlot() } }
        let request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30)
        for _ in 0..<4 {
            if Task.isCancelled { return nil }
            do {
                try await RateGate.shared.wait()
                if Task.isCancelled { return nil }
                let (data, resp) = try await URLSession.shared.data(for: request)
                let http = resp as? HTTPURLResponse
                if http?.statusCode == 429 {
                    await RateGate.shared.limited(retryAfter: http?.value(forHTTPHeaderField: "Retry-After"))
                    continue
                }
                guard http.map({ (200..<300).contains($0.statusCode) }) ?? false, let image = UIImage(data: data) else { return nil }
                await RateGate.shared.ok()
                memory.setObject(image, forKey: key as NSString)
                await disk.write(key, data)
                return image
            } catch {
                return nil
            }
        }
        return nil
    }
}

// 缩略图的磁盘缓存：Caches/thumbs/{id}.jpg。系统空间紧张时会自己清 Caches；超过 600MB 时删掉最久没看的，删到 400MB。
actor ThumbDisk {
    private let dir: URL
    private let limit: Int64 = 600 << 20
    private let target: Int64 = 400 << 20
    private var written: Int64 = 0

    init() {
        dir = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0].appendingPathComponent("thumbs", isDirectory: true)
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        Task { await self.trim() }
    }

    private func file(_ key: String) -> URL {
        // key 是 UUID（可能带 -large），只留安全的字符
        let safe = key.filter { $0.isLetter || $0.isNumber || $0 == "-" }
        return dir.appendingPathComponent(safe + ".jpg")
    }

    func read(_ key: String) -> UIImage? {
        let f = file(key)
        guard let data = try? Data(contentsOf: f), let image = UIImage(data: data) else { return nil }
        // 记下最近看过（按修改时间清理）
        try? FileManager.default.setAttributes([.modificationDate: Date()], ofItemAtPath: f.path)
        return image
    }

    func write(_ key: String, _ data: Data) {
        try? data.write(to: file(key), options: .atomic)
        written += Int64(data.count)
        if written > 64 << 20 {
            written = 0
            trim()
        }
    }

    func removeAll() {
        try? FileManager.default.removeItem(at: dir)
        try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        written = 0
    }

    private func trim() {
        let keys: [URLResourceKey] = [.contentModificationDateKey, .fileSizeKey]
        guard let files = try? FileManager.default.contentsOfDirectory(at: dir, includingPropertiesForKeys: keys) else { return }
        var items = files.compactMap { f -> (URL, Date, Int64)? in
            guard let v = try? f.resourceValues(forKeys: Set(keys)) else { return nil }
            return (f, v.contentModificationDate ?? .distantPast, Int64(v.fileSize ?? 0))
        }
        var total = items.reduce(0) { $0 + $1.2 }
        guard total > limit else { return }
        items.sort { $0.1 < $1.1 }
        for (f, _, size) in items {
            if total <= target { break }
            try? FileManager.default.removeItem(at: f)
            total -= size
        }
    }
}

// 缩略图格子
struct Thumb: View {
    let item: CloudItem
    @State private var image: UIImage?
    @State private var failed = false

    private var url: URL? { Cloud.shared.absolute(item.thumb ?? item.cover) }

    var body: some View {
        Color.secondary.opacity(0.15)
            .overlay {
                if let image = image ?? url.flatMap({ ThumbLoader.shared.cached($0) }) {
                    Image(uiImage: image).resizable().scaledToFill()
                } else if item.isFolder {
                    Image(systemName: "folder.fill").font(.largeTitle).foregroundStyle(Color.brand)
                } else if failed || url == nil {
                    Image(systemName: item.isVideo ? "video" : "photo").foregroundStyle(.secondary)
                }
            }
            .clipped()
            .overlay(alignment: .bottomLeading) {
                if item.isVideo, let d = item.duration, d > 0 {
                    Text(Duration.seconds(d).formatted(.time(pattern: .minuteSecond)))
                        .font(.caption2.bold()).foregroundStyle(.white).shadow(radius: 2).padding(4)
                }
            }
            // 滑出屏幕时系统取消这个任务：还在排队的就不下了
            .task(id: url) {
                guard let url, image == nil else { return }
                image = await ThumbLoader.shared.load(url)
                if image == nil && !Task.isCancelled { failed = true }
            }
    }
}
