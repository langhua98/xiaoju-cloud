#!/bin/bash
# 编译 src/ 里的 IPScanner，成品放在 out/Payload/IPScanner.app（没签名）。要先跑 fetch.sh。
# 用法：build.sh iphoneos|iphonesimulator
set -euo pipefail
sdk=$1
case $sdk in
  iphoneos) destination="generic/platform=iOS" arch=arm64 ;;
  iphonesimulator) destination="generic/platform=iOS Simulator" arch=$(uname -m) ;; # 模拟器和 Mac 用同一种芯片
esac
if ! (cd src && xcodebuild build -project IPScanner.xcodeproj -scheme IPScanner -configuration Release \
  -sdk "$sdk" -destination "$destination" -derivedDataPath build \
  ARCHS="$arch" CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO CODE_SIGN_IDENTITY="" \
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
