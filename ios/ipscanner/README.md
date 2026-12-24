# IPScanner 中文版

扫描同一 WiFi 里的设备和端口的 iPhone App，和小桔备份无关，只是借这个仓库的 GitHub Actions 编译。

源码是 [AlainL88/IPScanner](https://github.com/AlainL88/IPScanner)（MIT 许可证），编译时取固定的提交，这里只放改动：

- `zh-Hans.json`：中文译文；
- `localize.py`：把译文写进源码的翻译表，漏翻或占位符对不上会报错；
- `source.patch`：对源码的改动：
  - 关掉 iCloud 同步（自己签名没有这个权限），把几处写死的文字改成可翻译的；
  - 找到更多设备：端口拒绝连接也算在线；新增 `HostProbe.swift`，不回应 ping 的设备也能发现；
- `fetch.sh`、`build.sh`：取源码和汉化、编译；
- `probe_test.sh`（以及 `probe_test.swift`、`probe_test_devices.py`）：在虚拟网卡上测试设备探测。

推送到 `main` 以外的分支，或手动运行 Actions 里的「Build IPScanner (Chinese)」，会重新编译并覆盖 Release「ipscanner」。

要换上游版本：改 `.github/workflows/ipscanner.yml` 里的 `UPSTREAM_COMMIT`，补丁打不上或有新文字时编译会报错。
