#!/bin/bash
# 取 IPScanner 源码到 src/，打补丁、写入中文，选好 Xcode。版本由环境变量 UPSTREAM、UPSTREAM_COMMIT 决定。
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)

git init -q src
git -C src fetch -q --depth 1 "$UPSTREAM" "$UPSTREAM_COMMIT"
git -C src checkout -q FETCH_HEAD
git -C src apply "$here/source.patch"
python3 "$here/localize.py" src

sudo xcode-select -s "$(ls -d /Applications/Xcode_26*.app | sort -V | tail -1)"
xcodebuild -version
