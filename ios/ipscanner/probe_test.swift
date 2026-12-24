// 检查 HostProbe 和端口探测能不能分清设备在不在线。由 probe_test.sh 在虚拟网卡上运行。
import Foundation

func check(_ ok: Bool, _ what: String) {
    print(ok ? "通过" : "失败", what)
    if !ok { failures += 1 }
}
nonisolated(unsafe) var failures = 0

let subnet = (1...254).map { "10.99.0.\($0)" }
let start = Date()
let outcome = await HostProbe.sweep(subnet)
print("用时 \(Int(Date().timeIntervalSince(start))) 秒，回应 \(outcome.answered.sorted())，沉默 \(outcome.silent.sorted())，没人用 \(outcome.absent.count) 个")
if getuid() != 0 {
    // 被拦下时不能说"没人用"；万一没被拦，就该找到那两台沉默的设备
    check(outcome.absent.isEmpty || outcome.silent.count == 2, "没有本地网络权限时不下结论")
    exit(failures == 0 ? 0 : 1)
}
check(outcome.answered == ["10.99.0.1"], "回应查询的设备")
check(outcome.silent == ["10.99.0.50", "10.99.0.51"], "在线但不回应的设备")
check(outcome.absent.count == 251, "没人用的地址")
check(await HostProbe.isPresent("10.99.0.50"), "刷新状态：沉默的设备仍在线")
check(await !HostProbe.isPresent("10.99.0.77"), "刷新状态：没人用的地址不在线")

check(await PortScanService.isHostReachable(host: "127.0.0.1", probePorts: [1], timeout: 1), "端口没开也算在线")
check(await !PortScanService.isOpen(host: "127.0.0.1", port: 1, timeout: 1), "没开的端口不算开放")
check(await !PortScanService.isHostReachable(host: "10.99.0.77", timeout: 1), "没人用的地址连不上")
exit(failures == 0 ? 0 : 1)
