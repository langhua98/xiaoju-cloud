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

echo "--- 诊断"
ifconfig feth0; ifconfig feth1; netstat -rn -f inet | grep -E '10\.99|feth' || true
sudo tcpdump -l -n -e -i feth1 arp > td1.txt 2>&1 & 
sudo tcpdump -l -n -e -i feth0 arp > td0.txt 2>&1 &
sleep 2
python3 - <<'P'
import socket, time
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
for i in range(9):
    row = []
    for h in ("10.99.0.50", "10.99.0.77"):
        try: s.sendto(b"x", (h, 9)); row.append("ok")
        except OSError as e: row.append(e.strerror)
    print(i, row, flush=True); time.sleep(1.1)
P
arp -an -i feth0
sleep 1; echo feth1:; head -20 td1.txt; echo feth0:; head -20 td0.txt
echo "--- 诊断结束"
probe-test/run || { arp -an -i feth0 | grep -v incomplete || true; exit 1; }
