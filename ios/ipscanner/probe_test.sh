#!/bin/bash
# 在一对虚拟网卡（feth）上测试设备探测，不碰真实网络。只在 GitHub 的 Mac 上运行，要先跑 fetch.sh。
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
services=src/IPScanner/Services

mkdir -p probe-test
cp "$here/probe_test.swift" probe-test/main.swift
xcrun swiftc -swift-version 6 -o probe-test/run probe-test/main.swift \
  "$services"/{HostProbe,PortScanService}.swift "$services"/Concurrency/{AsyncSemaphore,ResumeOnce}.swift

sudo ifconfig feth0 create
sudo ifconfig feth1 create
trap 'sudo pkill -f probe_test_devices.py || true; kill $(jobs -p) 2>/dev/null || true; sudo ifconfig feth0 destroy; sudo ifconfig feth1 destroy' EXIT
sudo ifconfig feth0 peer feth1
sudo ifconfig feth1 up
sudo ifconfig feth0 inet 10.99.0.1/24 up
# 两台只回应地址查询的设备，和一台会回应 SSDP 的设备
sudo python3 "$here/probe_test_devices.py" &
python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(('10.99.0.1', 1900))
while True: s.sendto(b'ok', s.recvfrom(2048)[1])" &
sleep 2

# macOS 不给普通程序"本地网络"权限，正好当作手机上还没点"允许"；管理员身份不受限制
probe-test/run
sudo probe-test/run
