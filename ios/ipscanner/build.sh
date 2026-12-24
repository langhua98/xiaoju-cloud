#!/bin/bash
# 取 IPScanner 源码、写入中文、编译，成品放在 out/Payload/IPScanner.app（没签名）。
# 用法：build.sh iphoneos|iphonesimulator。版本由环境变量 UPSTREAM、UPSTREAM_COMMIT 决定。
set -euo pipefail
sdk=$1
here=$(cd "$(dirname "$0")" && pwd)

git init -q src
git -C src fetch -q --depth 1 "$UPSTREAM" "$UPSTREAM_COMMIT"
git -C src checkout -q FETCH_HEAD
git -C src apply "$here/source.patch"
python3 "$here/localize.py" src

sudo xcode-select -s "$(ls -d /Applications/Xcode_26*.app | sort -V | tail -1)"
xcodebuild -version

case $sdk in
  iphoneos) destination="generic/platform=iOS" ;;
  iphonesimulator) destination="generic/platform=iOS Simulator" ;;
esac
if ! (cd src && xcodebuild build -project IPScanner.xcodeproj -scheme IPScanner -configuration Release \
  -sdk "$sdk" -destination "$destination" -derivedDataPath build \
  ARCHS=arm64 CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO CODE_SIGN_IDENTITY="" \
  CURRENT_PROJECT_VERSION="${GITHUB_RUN_NUMBER:-1}") > build.log 2>&1; then
  grep -E "error:" build.log | sort -u | head -40 || true
  tail -40 build.log
  exit 1
fi

# 只留中文：手机系统是别的语言时也显示中文
app="src/build/Build/Products/Release-$sdk/IPScanner.app"
plutil -p "$app/zh-Hans.lproj/Localizable.strings" | grep -E '开始扫描|扫描端口'
rm -rf "$app/en.lproj" "$app/it.lproj"
plutil -replace CFBundleDevelopmentRegion -string zh-Hans "$app/Info.plist"
plutil -p "$app/Info.plist" | grep -E 'CFBundleIdentifier|ShortVersion|CFBundleVersion|MinimumOSVersion|LocalNetwork|Sideload|Region'
file "$app/IPScanner"
mkdir -p out/Payload
ditto "$app" out/Payload/IPScanner.app
