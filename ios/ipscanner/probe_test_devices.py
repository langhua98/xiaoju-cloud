"""在虚拟网卡 feth1 上假装两台开着防火墙的设备：只回应 ARP（地址查询），别的都不理。"""
import fcntl
import os
import struct

IPS = {bytes([10, 99, 0, n]): bytes([2, 0x11, 0x22, 0x33, 0x44, n]) for n in (50, 51)}
BIOCGBLEN, BIOCSETIF, BIOCIMMEDIATE, BIOCSHDRCMPLT = 0x40044266, 0x8020426C, 0x80044270, 0x80044275

for n in range(256):
    try:
        bpf = os.open(f"/dev/bpf{n}", os.O_RDWR)
        break
    except OSError:
        continue
fcntl.ioctl(bpf, BIOCSETIF, struct.pack("16s16x", b"feth1"))
fcntl.ioctl(bpf, BIOCIMMEDIATE, struct.pack("I", 1))
fcntl.ioctl(bpf, BIOCSHDRCMPLT, struct.pack("I", 1))
size = struct.unpack("I", fcntl.ioctl(bpf, BIOCGBLEN, b"\0" * 4))[0]
print("假设备已上线", flush=True)

while True:
    data = os.read(bpf, size)
    while len(data) >= 18:
        caplen, _, hdrlen = struct.unpack_from("IIH", data, 8)
        frame = data[hdrlen:hdrlen + caplen]
        data = data[(hdrlen + caplen + 3) & ~3:]
        if frame[12:14] != b"\x08\x06" or frame[20:22] != b"\x00\x01" or frame[38:42] not in IPS:
            continue
        mac, ip, asker_mac, asker_ip = IPS[frame[38:42]], frame[38:42], frame[22:28], frame[28:32]
        os.write(bpf, asker_mac + mac + b"\x08\x06" + frame[14:20] + b"\x00\x02" + mac + ip + asker_mac + asker_ip)
