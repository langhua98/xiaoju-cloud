#!/bin/bash
# 在一对虚拟网卡（feth）上测试设备探测，不碰真实网络。只在 GitHub 的 Mac 上运行，要先跑 fetch.sh。
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
services=src/IPScanner/Services

sudo ifconfig feth0 create
sudo ifconfig feth1 create
sudo ifconfig feth0 peer feth1
sudo ifconfig feth1 up
sudo ifconfig feth0 inet 10.99.0.1/24 up
# 两台"开着防火墙的设备"：地址解析得到，但什么都不回应
sudo arp -s 10.99.0.50 02:11:22:33:44:50
sudo arp -s 10.99.0.51 02:11:22:33:44:51
# 一台"会回应的设备"
python3 -c "
import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.bind(('10.99.0.1', 1900))
while True:
    s.sendto(b'ok', s.recvfrom(2048)[1])" &
responder=$!
trap 'kill $responder; sudo ifconfig feth0 destroy; sudo ifconfig feth1 destroy' EXIT

mkdir -p probe-test
cp "$here/probe_test.swift" probe-test/main.swift
xcrun swiftc -swift-version 6 -o probe-test/run probe-test/main.swift \
  "$services"/{HostProbe,PortScanService}.swift "$services"/Concurrency/{AsyncSemaphore,ResumeOnce}.swift
probe-test/run
