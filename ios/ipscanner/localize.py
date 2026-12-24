"""把 zh-Hans.json 写进 IPScanner 的翻译表。用法：python3 localize.py <IPScanner 源码目录>

源码里有没翻译到的文字，或者译文的占位符（%lld、%@）和原文对不上，就报错退出。
"""
import json
import pathlib
import re
import sys

here = pathlib.Path(__file__).parent
src = pathlib.Path(sys.argv[1])
zh = json.loads((here / "zh-Hans.json").read_text("utf-8"))
SKIP = {"", "·"}  # 不是文字
LOCAL_NETWORK = "IPScanner 需要访问本地网络，才能找到同一 WiFi 里的设备。"


def specifiers(text):
    """占位符按参数顺序排好：'%2$lld %1$@' -> ['@', 'lld']"""
    found = re.findall(r"%(?:(\d+)\$)?(lld|ld|@)", text)
    return [kind for _, kind in sorted((int(pos) if pos else i, kind) for i, (pos, kind) in enumerate(found, 1))]


def unit(text):
    return {"stringUnit": {"state": "translated", "value": text}}


def save(path, table):
    table["strings"] = dict(sorted(table["strings"].items()))
    path.write_text(json.dumps(table, ensure_ascii=False, indent=2, separators=(",", " : ")) + "\n", "utf-8")


errors = [f"占位符对不上：{k!r} -> {v!r}" for k, v in zh.items() if specifiers(k) != specifiers(v)]

path = src / "IPScanner/Resources/Localizable.xcstrings"
table = json.loads(path.read_text("utf-8"))
used = set(table["strings"])
for swift in (src / "IPScanner").rglob("*.swift"):
    literals = re.findall(r'String\(localized: "((?:[^"\\]|\\.)*)"', swift.read_text("utf-8"))
    used |= {text for text in literals if "\\(" not in text}
errors += [f"没有翻译：{key!r}" for key in sorted(used - SKIP - zh.keys())]
errors += [f"源码里已经没有：{key!r}" for key in sorted(zh.keys() - used)]
if errors:
    sys.exit("\n".join(errors))
for key, text in zh.items():
    table["strings"].setdefault(key, {}).setdefault("localizations", {})["zh-Hans"] = unit(text)
save(path, table)

path = src / "IPScanner/Resources/InfoPlist.xcstrings"
table = json.loads(path.read_text("utf-8"))
table["strings"]["NSLocalNetworkUsageDescription"]["localizations"]["zh-Hans"] = unit(LOCAL_NETWORK)
for key in ("CFBundleDisplayName", "CFBundleName"):
    table["strings"][key].setdefault("localizations", {})["zh-Hans"] = unit("IPScanner")
save(path, table)
print(f"已写入 {len(zh)} 条中文")
