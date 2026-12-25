import CommonCrypto
import CryptoKit
import Foundation

// 手机先上锁再传：照片在手机上用它自己的一把密钥加密，密文经机房中转（Hugging Face）直接写进 Telegram，
// 不再挤家里电脑那点上行带宽。中转只见过密文；密钥只交给家里电脑（几百字节），由它包好存进数据库。
// 只在打开 App、夜里充电备份时走这条路；锁屏后的后台上传扩展照旧把原文件传回家里。
// 服务端接口见 internal/api/sealed.go、internal/relay/upload.go。
enum SealedUpload {
    enum Outcome { case uploaded, skipped }

    // 中转不收（不在线、旧版中转、没登录）：调用方改走老路
    struct Unavailable: Error {}

    // 一次 PUT 传多少密文：断了只重传这一段
    private static let piece = 8 << 20

    // 中转上次说不收的时间：10 分钟内不再问，直接走老路（ready 为 false）
    private final class Pause: @unchecked Sendable {
        let lock = NSLock()
        var until = Date.distantPast
    }

    private static let pause = Pause()

    static var ready: Bool { pause.lock.withLock { Date() >= pause.until } }

    static func send(file: URL, name: String, server: String, headers: [String: String], session: String?,
                     progress: ((Int64) -> Void)? = nil) async throws -> Outcome
    {
        guard let session, let base = URL(string: server), pause.lock.withLock({ Date() >= pause.until }) else { throw Unavailable() }
        let handle = try FileHandle(forReadingFrom: file)
        defer { try? handle.close() }
        let size = Int64(try handle.seekToEnd())
        let digest = try sha256(handle)
        var key = Data(count: 32)
        guard key.withUnsafeMutableBytes({ SecRandomCopyBytes(kSecRandomDefault, 32, $0.baseAddress!) }) == errSecSuccess else {
            throw failure("生成密钥失败")
        }

        // 1. 问家里电脑要通行证（顺便交出密钥）
        var start = URLRequest(url: base.appendingPathComponent("api/sealed/start"), timeoutInterval: 30)
        start.httpMethod = "POST"
        start.setValue(session, forHTTPHeaderField: "X-Xiaoju-Session")
        start.setValue("application/json", forHTTPHeaderField: "Content-Type")
        start.setValue(encodedName(name), forHTTPHeaderField: "X-File-Name")
        for (k, v) in headers { start.setValue(v, forHTTPHeaderField: k) }
        start.httpBody = try JSONSerialization.data(withJSONObject: [
            "size": size, "sha256": digest, "key": key.base64EncodedString(),
        ])
        let (data, resp) = try await URLSession.shared.data(for: start)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        let begun = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
        if code == 503 || code == 401 || code == 404 {
            if code == 503 { pause.lock.withLock { pause.until = Date().addingTimeInterval(600) } }
            throw Unavailable()
        }
        guard code == 200 else { throw failure("HTTP \(code) \(String(decoding: data, as: UTF8.self))") }
        if begun["result"] as? String == "skipped" { return .skipped }
        guard let id = begun["id"] as? String, let relay = begun["relay"] as? String, let query = begun["query"] as? String,
              let partSize = (begun["part_size"] as? NSNumber)?.int64Value, partSize > 0
        else { throw failure("开始上传的回复不对：\(begun)") }

        // 2. 一块块加密、传给中转，拿收据
        var parts: [[String: Any]] = []
        let count = size == 0 ? 1 : Int((size + partSize - 1) / partSize)
        var sent: Int64 = 0
        for no in 0..<count {
            let begin = Int64(no) * partSize
            let length = min(partSize, size - begin)
            var iv = Data(count: 16)
            _ = iv.withUnsafeMutableBytes { SecRandomCopyBytes(kSecRandomDefault, 16, $0.baseAddress!) }
            let receipt = try await sendPart(handle, begin: begin, length: length, key: key, iv: iv,
                                             url: "\(relay)/\(no)?\(query)") { done in progress?(sent + done) }
            sent += length
            parts.append(["iv": iv.base64EncodedString(), "receipt": receipt])
        }

        // 3. 交收据记账
        var finish = URLRequest(url: base.appendingPathComponent("api/sealed/\(id)/finish"), timeoutInterval: 60)
        finish.httpMethod = "POST"
        finish.setValue(session, forHTTPHeaderField: "X-Xiaoju-Session")
        finish.setValue("application/json", forHTTPHeaderField: "Content-Type")
        finish.httpBody = try JSONSerialization.data(withJSONObject: ["parts": parts])
        var tries = 0
        while true {
            do {
                let (data, resp) = try await URLSession.shared.data(for: finish)
                let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
                guard code == 201 else { throw failure("记账失败：HTTP \(code) \(String(decoding: data, as: UTF8.self))") }
                return .uploaded
            } catch let error as URLError {
                tries += 1
                if tries > 5 { throw error }
                try await Task.sleep(nanoseconds: UInt64(tries) * 2_000_000_000)
            }
        }
    }

    // 传一块：每次读 8MB 明文、加密、PUT 到中转（?offset=）。断网就问中转收到哪了，接着传。
    private static func sendPart(_ handle: FileHandle, begin: Int64, length: Int64, key: Data, iv: Data, url: String,
                                 progress: (Int64) -> Void) async throws -> [String: Any]
    {
        var offset: Int64 = 0
        var retries = 0
        while true {
            try Task.checkCancellation()
            progress(offset)
            let n = Int(min(Int64(piece), length - offset))
            try handle.seek(toOffset: UInt64(begin + offset))
            let plain = n > 0 ? (try handle.read(upToCount: n) ?? Data()) : Data()
            guard plain.count == n else { throw failure("读文件失败") }
            let cipher = try aesCTR(plain, key: key, iv: iv, offset: offset)
            var put = URLRequest(url: URL(string: url + "&offset=\(offset)")!, timeoutInterval: 300)
            put.httpMethod = "PUT"
            put.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
            do {
                let (data, resp) = try await URLSession.shared.upload(for: put, from: cipher)
                let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
                let out = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
                switch code {
                case 200:
                    guard out["sig"] != nil else { throw failure("中转没给收据") }
                    return out
                case 202, 409: // 202：收到了，接着传；409：起点对不上（上一段其实收到了），从中转说的地方接着传
                    guard let next = (out["offset"] as? NSNumber)?.int64Value else { throw failure("中转 HTTP \(code) 没有进度") }
                    if code == 409 && next == offset { // 上一个请求还挂在中转那边：等一下
                        retries += 1
                        if retries > 10 { throw failure("中转一直忙") }
                        try await Task.sleep(nanoseconds: 3_000_000_000)
                    } else {
                        retries = 0
                    }
                    offset = next
                case 502 where offset + Int64(n) == length: // 收齐了但写 Telegram 失败：过一会儿发个空的让中转再写
                    retries += 1
                    if retries > 5 { throw failure("中转写 Telegram 失败") }
                    try await Task.sleep(nanoseconds: UInt64(retries) * 5_000_000_000)
                    offset = length
                default:
                    throw failure("中转 HTTP \(code) \(String(decoding: data, as: UTF8.self))")
                }
            } catch let error as URLError {
                retries += 1
                if retries > 5 { throw error }
                try await Task.sleep(nanoseconds: UInt64(retries) * 2_000_000_000)
                var ask = URLRequest(url: URL(string: url)!, timeoutInterval: 20)
                ask.httpMethod = "GET"
                if let (data, _) = try? await URLSession.shared.data(for: ask),
                   let next = ((try? JSONSerialization.jsonObject(with: data)) as? [String: Any])?["offset"] as? NSNumber
                {
                    offset = next.int64Value
                }
            }
        }
    }

    // AES-256-CTR（计数器是 IV 当作 128 位大端整数往上加，和服务端 crypto.NewCTRAt 一样）。
    // offset 是这一段在这一块里的位置，必须是 16 的倍数。
    static func aesCTR(_ input: Data, key: Data, iv: Data, offset: Int64) throws -> Data {
        precondition(offset % 16 == 0)
        var counter = [UInt8](iv)
        var add = UInt64(offset / 16), carry: UInt64 = 0
        for i in (0..<16).reversed() {
            let sum = UInt64(counter[i]) + (add & 0xff) + carry
            counter[i] = UInt8(sum & 0xff)
            carry = sum >> 8
            add >>= 8
        }
        var ref: CCCryptorRef?
        let made = key.withUnsafeBytes { k in
            CCCryptorCreateWithMode(CCOperation(kCCEncrypt), CCMode(kCCModeCTR), CCAlgorithm(kCCAlgorithmAES),
                                    CCPadding(ccNoPadding), counter, k.baseAddress, key.count, nil, 0, 0,
                                    CCModeOptions(kCCModeOptionCTR_BE), &ref)
        }
        guard made == kCCSuccess, let ref else { throw failure("加密失败（\(made)）") }
        defer { CCCryptorRelease(ref) }
        var out = Data(count: input.count)
        var moved = 0
        let status = out.withUnsafeMutableBytes { o in
            input.withUnsafeBytes { p in
                CCCryptorUpdate(ref, p.baseAddress, input.count, o.baseAddress, input.count, &moved)
            }
        }
        guard status == kCCSuccess, moved == input.count else { throw failure("加密失败（\(status)）") }
        return out
    }

    // 测手机加密多快（每秒字节数）：在内存里加密 64MB
    static func benchmark() -> Double {
        let data = Data(count: 64 << 20)
        let key = Data(count: 32), iv = Data(count: 16)
        let t = Date()
        var offset: Int64 = 0
        while offset < Int64(data.count) {
            let end = min(Int(offset) + piece, data.count)
            _ = try? aesCTR(data.subdata(in: Int(offset)..<end), key: key, iv: iv, offset: offset)
            offset = Int64(end)
        }
        return Double(data.count) / max(Date().timeIntervalSince(t), 0.001)
    }

    private static func sha256(_ handle: FileHandle) throws -> String {
        var hash = SHA256()
        try handle.seek(toOffset: 0)
        while let chunk = try handle.read(upToCount: 4 << 20), !chunk.isEmpty {
            hash.update(data: chunk)
        }
        return hash.finalize().map { String(format: "%02x", $0) }.joined()
    }

    private static func failure(_ text: String) -> NSError {
        NSError(domain: "xiaoju", code: 0, userInfo: [NSLocalizedDescriptionKey: text])
    }
}
