import AVKit
import Combine
import Photos
import SwiftUI
import UIKit

// 「照片」页：云盘「相册」里的照片、视频按拍摄日期排（新的在上），学 iCloud 照片、Google 相册。
// 右上角写着备份状态，点开是备份中心。底部「年 / 月 / 全部」换看法；滚动时右边出现时间轴，按住拖到某年某月松手就跳过去。
// 双指捏合换每行张数，点「选择」多选后可以下载到手机、删除。
// 选得快：在照片上横着一划直接进多选，划过的都选上，手指再上下移动接着选一整片，贴着屏幕上下边自动滚动；
// 从已选的开始划是一起取消。日期右边「选择」选一整天。删除后底部可以撤销。
struct PhotosView: View {
    @StateObject private var feed = GalleryFeed(folder: { try await Cloud.shared.rootFolder(named: "相册")?.id })

    var body: some View {
        NavigationStack {
            FeedGallery(feed: feed, title: "照片",
                        emptyText: "云盘「相册」里还没有照片。打开「自动备份」后，手机上的照片会自己传上来。")
        }
    }
}

// 接上 GalleryFeed 的照片网格：照片页、相簿、按标签看、地图上点开一叠都用它
struct FeedGallery: View {
    @ObservedObject var feed: GalleryFeed
    let title: String
    let emptyText: String
    var embedded = false
    var byMonth = false

    var body: some View {
        gallery
            .overlay(alignment: .top) {
                if !feed.error.isEmpty {
                    Text(feed.error).font(.footnote).padding(8).background(.thinMaterial, in: Capsule()).padding(.top, 4)
                }
            }
            .task { if !feed.loaded { await feed.load() } }
    }

    // 分开写明类型：全塞进一个表达式里编译器推不出来
    private var gallery: MediaGallery {
        let media: [CloudItem] = feed.items.filter { $0.isMedia }
        let empty: String = feed.loaded ? emptyText : (feed.error.isEmpty ? "正在加载…" : "")
        let feed = self.feed
        let more: (() async -> Void)? = feed.next == nil ? nil : { await feed.loadMore() }
        let newer: (() async -> Void)? = feed.start == 0 ? nil : { await feed.loadNewer() }
        return MediaGallery(items: media, title: title, emptyText: empty,
                            reload: { await feed.load() }, more: more, newer: newer,
                            jump: { await feed.jump(to: $0) },
                            timeline: feed.timeline, total: feed.total, pageKey: feed.pageKey,
                            embedded: embedded, byMonth: byMonth)
    }
}

// 照片网格：按天分组、捏合换列数、多选。照片页、相簿里共用。
// embedded：嵌在地图下半截里，不改页面标题、不放备份状态；byMonth：按月分组（地图上点开一个地方，看哪几次去的）。
struct MediaGallery: View {
    let items: [CloudItem]
    let title: String
    let emptyText: String
    let reload: () async -> Void
    var more: (() async -> Void)? = nil // 还有下一批时：滑到底部取下一批
    var newer: (() async -> Void)? = nil // 跳到过去某个月以后：往新的方向再取一批
    var jump: ((Timeline.Month) async -> Void)? = nil
    var timeline: Timeline? = nil
    var total: Int? = nil
    var pageKey = "" // 每取到一批就变，底部的「取下一批」跟着再跑一次
    var embedded = false
    var byMonth = false

    enum Mode: String, CaseIterable, Identifiable {
        case year = "年", month = "月", all = "全部"
        var id: String { rawValue }
    }

    @State private var mode = Mode.all
    @State private var focusYear: Int? // 从「年」点进「月」时先滚到这一年
    @State private var toTop = 0 // 加一：滚回最上面（跳到某个月以后）
    @State private var keepAt: Date? // 往上接了一批新的以后，滚回原来那天
    @State private var scrolling = false
    @State private var scrubbing = false
    @State private var showScrubber = false

    @State private var columns = UserDefaults.standard.object(forKey: "gallery.columns") as? Int ?? 4
    @State private var selecting = false
    @State private var selected = Set<String>()
    @State private var viewing: CloudItem?
    @State private var working = ""
    @State private var confirmDelete = false
    @State private var removed = Set<String>() // 刚删掉的，等下次加载前先藏起来
    @State private var sharing: CloudItem?
    @State private var undo: [CloudItem] = [] // 刚移进回收站的，底部「撤销」能放回去
    @State private var frames = CellFrames()
    @State private var swipe: SwipeState?

    private static let steps = [3, 4, 5, 7]

    // 划选：从 anchor 划到手指下那张，中间的都设成 mode；划回来时没划到的恢复成开始时的样子（和 iPhone 照片一样）
    struct SwipeState {
        var order: [String]
        var anchor: Int
        var base: Set<String>
        var mode: Bool
        var last: Int
    }

    private var visible: [CloudItem] { items.filter { !removed.contains($0.id) } }

    private var days: [(day: Date, items: [CloudItem])] {
        let cal = Calendar.current
        let groups = Dictionary(grouping: visible) { item in
            byMonth ? (cal.dateInterval(of: .month, for: item.date)?.start ?? item.date) : cal.startOfDay(for: item.date)
        }
        return groups.keys.sorted(by: >).map { day in
            (day, groups[day]!.sorted { $0.date > $1.date })
        }
    }

    // 有时间轴、不止一个月时才有「年 / 月 / 全部」和右边的拖动条
    private var hasTimeline: Bool { !embedded && jump != nil && (timeline?.months.count ?? 0) > 1 }

    private var subtitle: String {
        if selecting || embedded { return "" }
        if let timeline { return timeline.summary }
        return total.map { "\($0.formatted()) 项" } ?? ""
    }

    var body: some View {
        content
            .modifier(GalleryTitle(title: selecting ? (selected.isEmpty ? "选择项目" : "已选 \(selected.count) 项") : title,
                                   subtitle: subtitle, hidden: embedded))
        .toolbar {
            if selecting && !embedded {
                ToolbarItem(placement: .topBarLeading) {
                    Button(selected.count == visible.count ? "全不选" : "全选") {
                        selected = selected.count == visible.count ? [] : Set(visible.map(\.id))
                    }
                }
            }
            if !selecting && !embedded {
                ToolbarItem(placement: .topBarTrailing) { BackupPill() }
                ToolbarSpacer(.fixed, placement: .topBarTrailing)
            }
            if mode == .all && !visible.isEmpty {
                ToolbarItem(placement: .topBarTrailing) {
                    Button(selecting ? "完成" : "选择") {
                        selecting.toggle()
                        selected = []
                    }
                }
            }
        }
        .safeAreaInset(edge: .bottom) {
            if selecting {
                selectionBar
            } else if !working.isEmpty {
                Text(working).font(.footnote).padding(.horizontal, 14).padding(.vertical, 8)
                    .background(.thinMaterial, in: Capsule()).padding(.bottom, 8)
            } else if !undo.isEmpty {
                HStack(spacing: 14) {
                    Text("已移进回收站 \(undo.count) 项").font(.footnote)
                    Button("撤销") { Task { await restoreUndo() } }.font(.footnote.bold())
                }
                .padding(.horizontal, 16).padding(.vertical, 8)
                .background(.thinMaterial, in: Capsule()).padding(.bottom, 8)
                .task(id: undo.map(\.id)) {
                    try? await Task.sleep(for: .seconds(8))
                    if !Task.isCancelled { undo = [] }
                }
            } else if hasTimeline {
                modePicker
            }
        }
        .fullScreenCover(item: $viewing) { item in
            MediaViewer(items: visible, start: item) { gone in removed.insert(gone.id) }
        }
        .sheet(item: $sharing) { ShareLinkSheet(item: $0) }
        .confirmationDialog("把 \(selected.count) 项移进回收站？", isPresented: $confirmDelete, titleVisibility: .visible) {
            Button("移进回收站", role: .destructive) { Task { await deleteSelected() } }
        } message: {
            Text("删除后马上可以撤销；30 天内也可以在「我的 → 回收站」里恢复。")
        }
    }

    @ViewBuilder
    private var content: some View {
        if mode != .all, let timeline, hasTimeline {
            PeriodGrid(timeline: timeline, years: mode == .year, focusYear: focusYear) { month in
                if mode == .year {
                    focusYear = month.year
                    withAnimation { mode = .month }
                } else {
                    withAnimation { mode = .all }
                    go(to: month)
                }
            }
        } else {
            ScrollViewReader { proxy in
                grid
                    .onChange(of: toTop) { _, _ in proxy.scrollTo(Self.topID, anchor: .top) }
                    .onChange(of: keepAt) { _, day in
                        guard let day else { return }
                        proxy.scrollTo(day, anchor: .top)
                        keepAt = nil
                    }
            }
            .overlay(alignment: .trailing) {
                if hasTimeline, !selecting, showScrubber || scrubbing, let timeline {
                    TimeScrubber(months: timeline.months, dragging: $scrubbing) { go(to: $0) }
                        .transition(.opacity)
                }
            }
            // 滚动时出现，停下 2 秒后收起来，不挡最右边那列照片
            .task(id: scrolling || scrubbing) {
                if scrolling || scrubbing {
                    withAnimation { showScrubber = true }
                } else {
                    try? await Task.sleep(for: .seconds(2))
                    if !Task.isCancelled { withAnimation { showScrubber = false } }
                }
            }
        }
    }

    // 从这个月的第一张开始重新取，再滚到最上面
    private func go(to month: Timeline.Month) {
        guard let jump else { return }
        Task {
            await jump(month)
            toTop += 1
        }
    }

    private var modePicker: some View {
        HStack(spacing: 0) {
            ForEach(Mode.allCases) { m in
                Button {
                    focusYear = nil
                    withAnimation { mode = m }
                } label: {
                    Text(m.rawValue).font(.subheadline.weight(.semibold))
                        .foregroundStyle(mode == m ? Color(UIColor.systemBackground) : Color.primary)
                        .padding(.horizontal, 20).padding(.vertical, 8)
                        .background { if mode == m { Capsule().fill(Color.primary) } }
                        .contentShape(Capsule())
                }
                .buttonStyle(.plain)
                .accessibilityAddTraits(mode == m ? .isSelected : [])
            }
        }
        .padding(3)
        .glassEffect(.regular, in: .capsule)
        .padding(.bottom, 8)
    }

    private static let topID = "gallery.top"

    private var grid: some View {
        ScrollView {
            Color.clear.frame(height: 0).id(Self.topID)
            if let newer {
                HStack(spacing: 10) {
                    Button("看更新的照片") {
                        let day = days.first?.day
                        Task {
                            await newer()
                            keepAt = day
                        }
                    }
                    Button("回到最新") {
                        Task {
                            await reload()
                            toTop += 1
                        }
                    }
                }
                .font(.subheadline).buttonStyle(.bordered).buttonBorderShape(.capsule).padding(.vertical, 8)
            }
            if visible.isEmpty {
                Text(emptyText).font(.callout).foregroundStyle(.secondary).multilineTextAlignment(.center).padding(40)
            }
            LazyVStack(alignment: .leading, spacing: 10, pinnedViews: [.sectionHeaders]) {
                ForEach(days, id: \.day) { group in
                    Section {
                        LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 2), count: columns), spacing: 2) {
                            ForEach(group.items) { item in
                                cell(item)
                                    .onGeometryChange(for: CGRect.self) { $0.frame(in: .named(Self.space)) } action: { frames.rects[item.id] = $0 }
                                    .onDisappear { frames.rects[item.id] = nil } // 只记屏幕上的，滚走的位置可能已经变了
                            }
                        }
                    } header: {
                        HStack {
                            Text(dayTitle(group.day)).font(.subheadline.bold())
                            Text(placeTitle(group.items)).font(.footnote).foregroundStyle(.secondary).lineLimit(1)
                            Spacer()
                            if selecting {
                                let all = group.items.allSatisfy { selected.contains($0.id) }
                                Button(all ? "取消选择" : "选择") {
                                    let ids = group.items.map(\.id)
                                    if all { selected.subtract(ids) } else { selected.formUnion(ids) }
                                }
                                .font(.subheadline)
                            }
                        }
                        .padding(.horizontal, 12).padding(.vertical, 6)
                        .background(.bar)
                    }
                }
                // 滑到底部：取下一批（加进来以后还在屏幕上就接着取）。放在懒加载的列表里，滑到才算出现
                if let more {
                    ProgressView().frame(maxWidth: .infinity).padding(20)
                        .task(id: pageKey) { await more() }
                }
            }
            .coordinateSpace(.named(Self.space))
            .gesture(SwipeSelect(space: Self.space, onChange: swipeMoved, onEnd: { swipe = nil }))
            Color.clear.frame(height: selecting ? 80 : 0)
        }
        // 下拉刷新的任务会在界面刷新时被系统取消，正在进行的请求跟着报「cancelled」；放到单独的任务里跑完
        .refreshable {
            removed = []
            await Task { await reload() }.value
        }
        .onScrollPhaseChange { _, phase in scrolling = phase != .idle }
        .simultaneousGesture(
            MagnifyGesture()
                .onEnded { value in zoom(value.magnification) }
        )
    }

    private func cell(_ item: CloudItem) -> some View {
        Button {
            if selecting {
                if selected.contains(item.id) { selected.remove(item.id) } else { selected.insert(item.id) }
            } else {
                viewing = item
            }
        } label: {
            Thumb(item: item)
                .aspectRatio(1, contentMode: .fit)
                .overlay(alignment: .topTrailing) {
                    if selecting {
                        Image(systemName: selected.contains(item.id) ? "checkmark.circle.fill" : "circle")
                            .font(.title3)
                            .foregroundStyle(Color.white, selected.contains(item.id) ? Color.brand : Color.black.opacity(0.3))
                            .padding(4)
                    }
                }
                .overlay {
                    if selected.contains(item.id) { Rectangle().stroke(Color.brand, lineWidth: 3) }
                }
        }
        .buttonStyle(.plain)
        .contextMenu {
            Button("分享链接", systemImage: "link") { sharing = item }
            Button("存到手机", systemImage: "square.and.arrow.down") { Task { await saveOne(item) } }
        }
    }

    private var selectionBar: some View {
        VStack(spacing: 4) {
            if !working.isEmpty {
                Text(working).font(.caption).foregroundStyle(.secondary)
            } else if embedded {
                Text("已选 \(selected.count) 项").font(.caption).foregroundStyle(.secondary)
            }
            HStack {
                Button { Task { await saveSelected() } } label: { Label("存到手机", systemImage: "square.and.arrow.down") }
                Spacer()
                Button(role: .destructive) { confirmDelete = true } label: {
                    Label(selected.count > 1 ? "删除 \(selected.count) 项" : "删除", systemImage: "trash")
                }
            }
            .disabled(selected.isEmpty || !working.isEmpty)
        }
        .padding(.horizontal, 24).padding(.vertical, 12)
        .background(.bar)
    }

    private func zoom(_ scale: CGFloat) {
        guard let i = Self.steps.firstIndex(of: columns) else { columns = 4; return }
        if scale > 1.2, i > 0 { columns = Self.steps[i - 1] }
        if scale < 0.8, i < Self.steps.count - 1 { columns = Self.steps[i + 1] }
        UserDefaults.standard.set(columns, forKey: "gallery.columns")
    }

    private func dayTitle(_ day: Date) -> String {
        let cal = Calendar.current
        if !byMonth && cal.isDateInToday(day) { return "今天" }
        if !byMonth && cal.isDateInYesterday(day) { return "昨天" }
        let zh = Locale(identifier: "zh_CN")
        if byMonth { return day.formatted(.dateTime.locale(zh).year().month()) }
        if cal.component(.year, from: day) == cal.component(.year, from: Date()) {
            return day.formatted(.dateTime.locale(zh).month().day().weekday(.wide))
        }
        return day.formatted(.dateTime.locale(zh).year().month().day())
    }

    // 日期旁边写拍摄地：「上海」「京都等 3 地」
    private func placeTitle(_ items: [CloudItem]) -> String {
        if byMonth { return "" }
        let names = Dictionary(grouping: items.compactMap(\.place)) { $0 }
        guard let top = names.max(by: { ($0.value.count, $1.key) < ($1.value.count, $0.key) })?.key else { return "" }
        return names.count > 1 ? "\(top)等 \(names.count) 地" : top
    }

    // 几张一起删（每次最多 4 个请求），几百张也很快
    private func deleteSelected() async {
        let picked = visible.filter { selected.contains($0.id) }
        working = "正在删除 0/\(picked.count)"
        var done: [CloudItem] = []
        await Cloud.eachLimit(picked) { item in
            (try? await Cloud.shared.trash(item)) != nil
        } progress: { item, ok in
            if ok {
                removed.insert(item.id)
                done.append(item)
            }
            working = "正在删除 \(done.count)/\(picked.count)"
        }
        working = done.count == picked.count ? "" : "有 \(picked.count - done.count) 项没删掉，稍后再试"
        selected = []
        selecting = false
        undo = done
        if !working.isEmpty {
            try? await Task.sleep(for: .seconds(3))
            working = ""
        }
    }

    // 撤销：刚删的放回原处
    private func restoreUndo() async {
        let list = undo
        undo = []
        working = "正在放回…"
        await Cloud.eachLimit(list) { item in
            (try? await Cloud.shared.send("POST", "/api/files/\(item.id)/restore")) != nil
        } progress: { item, ok in
            if ok { removed.remove(item.id) }
        }
        working = ""
        await reload()
    }

    // MARK: 划选

    private static let space = "gallery"

    private func swipeMoved(_ point: CGPoint, _ start: CGPoint) {
        if swipe == nil {
            // 刚开始划：从手指按下的那张开始
            guard let first = frames.id(at: start) else { return }
            let order = days.flatMap { $0.items.map(\.id) }
            guard let anchor = order.firstIndex(of: first) else { return }
            if !selecting { selecting = true; selected = [] }
            swipe = SwipeState(order: order, anchor: anchor, base: selected, mode: !selected.contains(first), last: -1)
            apply(anchor)
        }
        guard let id = frames.id(at: point), let i = swipe?.order.firstIndex(of: id), i != swipe?.last else { return }
        apply(i)
    }

    private func apply(_ i: Int) {
        guard var s = swipe else { return }
        s.last = i
        swipe = s
        let range = min(s.anchor, i)...max(s.anchor, i)
        var next = s.base
        for k in range { if s.mode { next.insert(s.order[k]) } else { next.remove(s.order[k]) } }
        if next != selected {
            selected = next
            UISelectionFeedbackGenerator().selectionChanged()
        }
    }

    // 下载原图 / 原视频存进手机的「照片」
    private func saveSelected() async {
        let picked = visible.filter { selected.contains($0.id) }
        var saved = 0
        for (i, item) in picked.enumerated() {
            working = "正在存 \(i + 1)/\(picked.count)"
            do {
                try await MediaSaver.save(item)
                saved += 1
            } catch {
                working = "\(item.name)：\(error.localizedDescription)"
                try? await Task.sleep(for: .seconds(2))
            }
        }
        working = ""
        selected = []
        selecting = false
    }

    // 长按一张「存到手机」
    private func saveOne(_ item: CloudItem) async {
        working = "正在存到手机…"
        do {
            try await MediaSaver.save(item) { working = "正在存到手机 \(Int($0 * 100))%" }
            working = "已存到手机的「照片」"
        } catch {
            working = "\(item.name)：\(error.localizedDescription)"
        }
        try? await Task.sleep(for: .seconds(2))
        working = ""
    }
}

// 每个格子在网格里的位置（划选时看手指下面是哪张）。只是查表用，改了不用刷新界面，所以放在类里
final class CellFrames {
    var rects: [String: CGRect] = [:]

    func id(at point: CGPoint) -> String? {
        rects.first { $0.value.contains(point) }?.key
    }
}

// 网格上横着一划：开始划选，竖着划照样滚动（滚动要等它不成立才开始，只差一点点距离）。
// 从屏幕左边缘划是返回上一页，不算。划选中手指贴近上下边时自动滚动，越靠边越快。
// onChange(手指位置, 开始划的位置)，都是 space 这个坐标系里的
struct SwipeSelect: UIGestureRecognizerRepresentable {
    let space: String
    let onChange: (CGPoint, CGPoint) -> Void
    let onEnd: () -> Void

    func makeCoordinator(converter: CoordinateSpaceConverter) -> Coordinator { Coordinator() }

    func makeUIGestureRecognizer(context: Context) -> UIPanGestureRecognizer {
        let pan = UIPanGestureRecognizer()
        pan.maximumNumberOfTouches = 1
        pan.delegate = context.coordinator
        return pan
    }

    func handleUIGestureRecognizerAction(_ pan: UIPanGestureRecognizer, context: Context) {
        let c = context.coordinator
        switch pan.state {
        case .began, .changed:
            let here = context.converter.location(in: .named(space))
            if pan.state == .began {
                let t = pan.translation(in: pan.view)
                c.start = CGPoint(x: here.x - t.x, y: here.y - t.y)
                c.pan = pan
                c.scroll = Coordinator.scrollView(around: pan)
            }
            if let sv = c.scroll {
                let p = pan.location(in: sv) // 滚动内容里的位置；和 space 都跟着内容走，差是固定的
                c.delta = CGPoint(x: here.x - p.x, y: here.y - p.y)
            }
            let start = c.start
            c.report = { onChange($0, start) }
            onChange(here, start)
            c.follow()
        default:
            c.stop()
            onEnd()
        }
    }

    final class Coordinator: NSObject, UIGestureRecognizerDelegate {
        var start = CGPoint.zero
        var delta = CGPoint.zero
        weak var scroll: UIScrollView?
        weak var pan: UIPanGestureRecognizer?
        var report: ((CGPoint) -> Void)?
        private var link: CADisplayLink?

        func gestureRecognizerShouldBegin(_ g: UIGestureRecognizer) -> Bool {
            guard let pan = g as? UIPanGestureRecognizer else { return true }
            let v = pan.velocity(in: pan.view)
            let at = pan.location(in: nil).x - pan.translation(in: nil).x
            return abs(v.x) > abs(v.y) * 1.2 && at > 30
        }

        // 滚动（UIScrollView 的拖动）要等划选不成立才开始
        func gestureRecognizer(_ g: UIGestureRecognizer, shouldBeRequiredToFailBy other: UIGestureRecognizer) -> Bool {
            other.view is UIScrollView && other is UIPanGestureRecognizer
        }

        // 手势所在的滚动视图：先往上找，找不到就在下面找包含手指的那个
        static func scrollView(around pan: UIPanGestureRecognizer) -> UIScrollView? {
            var v = pan.view
            while let cur = v {
                if let sv = cur as? UIScrollView { return sv }
                v = cur.superview
            }
            var queue = pan.view.map { [$0] } ?? []
            var found: UIScrollView?
            while !queue.isEmpty {
                let cur = queue.removeFirst()
                if let sv = cur as? UIScrollView, sv.bounds.contains(pan.location(in: sv)) { found = sv }
                queue += cur.subviews
            }
            return found
        }

        func follow() {
            guard link == nil, scroll != nil else { return }
            let l = CADisplayLink(target: self, selector: #selector(tick))
            l.add(to: .main, forMode: .common)
            link = l
        }

        func stop() {
            link?.invalidate()
            link = nil
            report = nil
        }

        @objc private func tick() {
            guard let sv = scroll, let pan, pan.state == .began || pan.state == .changed else { stop(); return }
            let y = pan.location(in: sv).y - sv.contentOffset.y // 手指在屏幕上（滚动视图可见部分里）的高度
            let top = sv.adjustedContentInset.top + 60
            let bottom = sv.bounds.height - sv.adjustedContentInset.bottom - 60
            var speed: CGFloat = 0
            if y < top { speed = -min(18, (top - y) / 4 + 3) } else if y > bottom { speed = min(18, (y - bottom) / 4 + 3) }
            guard speed != 0 else { return }
            let minY = -sv.adjustedContentInset.top
            let maxY = max(minY, sv.contentSize.height + sv.adjustedContentInset.bottom - sv.bounds.height)
            let to = min(maxY, max(minY, sv.contentOffset.y + speed))
            guard to != sv.contentOffset.y else { return }
            sv.contentOffset.y = to
            let p = pan.location(in: sv)
            report?(CGPoint(x: p.x + delta.x, y: p.y + delta.y))
        }
    }
}

// 缩略图格子 Thumb 在 RateGate.swift（限流时排队、等一会儿再下）

// 右上角的备份状态：「备份中 · 还剩 128」「已备份」「3 个没传上」，点开是备份中心
struct BackupPill: View {
    @ObservedObject private var auto = AutoBackup.shared
    @ObservedObject private var left = BackupLeft.shared
    @State private var showing = false

    var body: some View {
        Button { showing = true } label: {
            HStack(spacing: 5) {
                if auto.running { ProgressView().controlSize(.mini).tint(.brand) } else { Image(systemName: look.symbol).font(.caption.bold()) }
                Text(look.text).font(.subheadline.weight(.semibold)).monospacedDigit().lineLimit(1)
            }
            .foregroundStyle(look.color)
        }
        .accessibilityLabel("备份状态：\(look.text)")
        .fullScreenCover(isPresented: $showing) { BackupView() }
        // 备份时每 10 秒重算一次还剩几张
        .task(id: auto.running) {
            await left.refresh()
            while auto.running && !Task.isCancelled {
                try? await Task.sleep(for: .seconds(10))
                await left.refresh()
            }
        }
    }

    private var look: (text: String, symbol: String, color: Color) {
        let n = left.count ?? 0
        if auto.running { return (n > 0 ? "备份中 · 还剩 \(n.formatted())" : "备份中", "arrow.up", .brand) }
        if !auto.failures.isEmpty { return ("\(auto.failures.count) 个没传上", "exclamationmark", .red) }
        if auto.isPaused { return ("已暂停", "pause.fill", .secondary) }
        if !auto.enabled { return ("备份已关", "pause.fill", .secondary) }
        if n > 0 { return ("还剩 \(n.formatted())", "clock", .secondary) }
        return left.count == nil ? ("备份", "arrow.up", .secondary) : ("已备份", "checkmark", .green)
    }
}

// 手机上还有几张没备份。每个页面右上角都要显示，共用一份，最多 5 秒算一次；没给照片权限时是 nil
@MainActor
final class BackupLeft: ObservableObject {
    static let shared = BackupLeft()
    @Published private(set) var count: Int?
    private var at = Date.distantPast

    func refresh() async {
        guard PHPhotoLibrary.authorizationStatus(for: .readWrite) == .authorized else {
            count = nil
            return
        }
        guard Date().timeIntervalSince(at) > 5 else { return }
        at = Date()
        count = await Task.detached(priority: .utility) {
            AutoBackup.shared.tally(target: "all", assets: AutoBackup.allPhotos()).remaining
        }.value
    }
}

// 小圆环样子的备份状态（「我的」页那一行、登录页右上角）：备份中转圈，完成变绿，有没传上去的变红；点开是备份中心
struct BackupRing: View {
    @ObservedObject private var auto = AutoBackup.shared
    @State private var showing = false

    var body: some View {
        Button { showing = true } label: {
            ZStack {
                Circle().stroke(Color.secondary.opacity(0.25), lineWidth: 2.5)
                if auto.running {
                    Circle().trim(from: 0, to: 0.7)
                        .stroke(Color.brand, style: StrokeStyle(lineWidth: 2.5, lineCap: .round))
                        .rotationEffect(.degrees(-90))
                } else {
                    Circle().stroke(tint, lineWidth: 2.5)
                }
                Image(systemName: icon).font(.system(size: 11, weight: .bold)).foregroundStyle(tint)
            }
            .frame(width: 26, height: 26)
        }
        .accessibilityLabel("备份状态")
        .fullScreenCover(isPresented: $showing) { BackupView() }
    }

    private var tint: Color {
        if !auto.failures.isEmpty { return .red }
        if auto.running { return .brand }
        return auto.enabled ? .green : .secondary
    }

    private var icon: String {
        if !auto.failures.isEmpty { return "exclamationmark" }
        if auto.running { return "arrow.up" }
        return auto.enabled ? "checkmark" : "pause"
    }
}

// 看大图、放视频：左右滑换下一张，下滑或点「完成」关闭；顶上是拍摄时间和地点，上滑（或点 ⓘ）出信息卡；
// 底部可以分享链接、存到手机、删除。
struct MediaViewer: View {
    let items: [CloudItem]
    let start: CloudItem
    let onDelete: (CloudItem) -> Void

    @Environment(\.dismiss) private var dismiss
    @State private var current: String = ""
    @State private var sharing: CloudItem?
    @State private var note = ""
    @State private var confirmDelete = false
    @State private var showInfo = false
    @State private var infos: [String: FileInfo] = [:] // 看过的，来回滑不用再问

    private var item: CloudItem? { items.first { $0.id == current } }

    // 「京都府 京都」：国家不写
    private var place: String {
        guard let item else { return "" }
        let names = infos[item.id]?.tags.filter { $0.kind == "place" }.map(\.name) ?? []
        return names.isEmpty ? item.place ?? "" : names.suffix(2).joined(separator: " ")
    }

    var body: some View {
        NavigationStack {
            TabView(selection: $current) {
                ForEach(items) { item in
                    MediaPage(item: item, active: item.id == current).tag(item.id)
                }
            }
            .tabViewStyle(.page(indexDisplayMode: .never))
            .background(Color.black)
            .ignoresSafeArea(edges: .bottom)
            .gesture(DragGesture().onEnded { v in
                guard abs(v.translation.height) > abs(v.translation.width) else { return }
                if v.translation.height > 120 { dismiss() }
                if v.translation.height < -80 { showInfo = true }
            })
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .principal) {
                    if let item {
                        VStack(spacing: 0) {
                            Text(item.date.formatted(date: .abbreviated, time: .shortened)).font(.subheadline.bold())
                            let line = note.isEmpty ? place : note
                            if !line.isEmpty { Text(line).font(.caption2).foregroundStyle(.secondary) }
                        }
                    }
                }
                ToolbarItem(placement: .topBarLeading) { Button("完成") { dismiss() } }
                ToolbarItemGroup(placement: .bottomBar) {
                    Button { sharing = item } label: { Image(systemName: "link") }.accessibilityLabel("分享链接")
                    Spacer()
                    Button { Task { await save() } } label: { Image(systemName: "square.and.arrow.down") }.accessibilityLabel("存到手机")
                    Spacer()
                    Button { showInfo = true } label: { Image(systemName: "info.circle") }.accessibilityLabel("信息")
                    Spacer()
                    Button(role: .destructive) { confirmDelete = true } label: { Image(systemName: "trash") }.accessibilityLabel("删除")
                }
            }
            .toolbarBackground(.visible, for: .navigationBar, .bottomBar)
            .sheet(item: $sharing) { ShareLinkSheet(item: $0) }
            .sheet(isPresented: $showInfo) {
                if let item {
                    InfoSheet(item: item, info: infos[item.id]) { tag in
                        showInfo = false
                        dismiss()
                        AppNav.shared.open(.tag(tag))
                    }
                    .presentationDetents([.medium, .large])
                }
            }
            .confirmationDialog("移进回收站？", isPresented: $confirmDelete) {
                Button("移进回收站", role: .destructive) { Task { await remove() } }
            }
        }
        .onAppear { current = start.id }
        // 停下来看一张时，提前把左右各一张照片的大图取好：滑过去马上是清楚的，不用再等
        .task(id: current) {
            guard let i = items.firstIndex(where: { $0.id == current }) else { return }
            try? await Task.sleep(for: .milliseconds(400))
            if Task.isCancelled { return }
            for j in [i + 1, i - 1] where items.indices.contains(j) {
                ViewerCache.shared.prefetch(items[j])
            }
        }
        // 停在一张上才去问它的标签，快速滑过的不问
        .task(id: current) {
            guard !current.isEmpty, infos[current] == nil, let item else { return }
            try? await Task.sleep(for: .milliseconds(300))
            guard !Task.isCancelled, let info = try? await Cloud.shared.info(of: item) else { return }
            infos[item.id] = info
        }
    }

    private func save() async {
        guard let item else { return }
        note = "正在存到手机…"
        do {
            try await MediaSaver.save(item) { note = "正在存到手机 \(Int($0 * 100))%" }
            note = "已存到手机的「照片」"
        } catch {
            note = error.localizedDescription
        }
    }

    private func remove() async {
        guard let item else { return }
        do {
            try await Cloud.shared.trash(item)
            onDelete(item)
            if items.count <= 1 { dismiss() } else if let next = items.first(where: { $0.id != item.id }) { current = next.id }
        } catch {
            note = error.localizedDescription
        }
    }
}

// 一张：照片先显示大图预览，视频用系统播放器（服务端支持 Range，可以拖动）；
// 视频开始播放前先铺满显示服务端截的第一帧大图，代替小缩略图和一片黑
struct MediaPage: View {
    let item: CloudItem
    let active: Bool

    @State private var link: FileLink?
    @State private var player: AVPlayer?
    @State private var started = false // 视频已经开始播放（出画面了），去掉第一帧大图
    @State private var error = ""
    @State private var zoom: CGFloat = 1

    var body: some View {
        ZStack {
            Color.black
            if let player {
                VideoPlayer(player: player)
                    .overlay {
                        if !started {
                            VideoPoster(item: item, url: Cloud.shared.absolute(link?.preview))
                                .allowsHitTesting(false) // 不挡住播放器的按钮
                        }
                    }
            } else if let image = ViewerCache.shared.image(item.id) {
                Image(uiImage: image).resizable().scaledToFit()
                    .scaleEffect(zoom)
                    .gesture(MagnifyGesture().onChanged { zoom = max(1, $0.magnification) }.onEnded { _ in withAnimation { zoom = 1 } })
            } else if let link, let url = Cloud.shared.absolute(link.preview ?? link.url) {
                AsyncImage(url: url) { phase in
                    if let image = phase.image {
                        image.resizable().scaledToFit()
                            .scaleEffect(zoom)
                            .gesture(MagnifyGesture().onChanged { zoom = max(1, $0.magnification) }.onEnded { _ in withAnimation { zoom = 1 } })
                    } else if phase.error != nil {
                        Text("加载失败").foregroundStyle(.white)
                    } else {
                        Thumb(item: item).scaledToFit()
                    }
                }
            } else if !error.isEmpty {
                Text(error).foregroundStyle(.white).padding()
            } else {
                Thumb(item: item).scaledToFit().overlay { ProgressView() }
            }
        }
        // 只给当前这张（和左右滑到的）要地址：每要一次都算看了一张，格子口令按这个抽查
        .task(id: active) {
            guard active, link == nil else {
                if !active { player?.pause() }
                return
            }
            // 提前取好的：直接用（大图已经在内存里了）
            if !item.isVideo, ViewerCache.shared.image(item.id) != nil, let l = ViewerCache.shared.link(item.id) {
                link = l
                return
            }
            do {
                let l = try await Cloud.shared.link(for: item)
                link = l
                if item.isVideo, let direct = Cloud.shared.absolute(l.url) {
                    // 有中转先走中转；播不了（中转出问题）再换回直接从家里电脑播
                    let viaRelay = Cloud.shared.absolute(l.stream)
                    let p = AVPlayer(url: viaRelay ?? direct)
                    player = p
                    p.play()
                    Task { @MainActor in
                        for await status in p.publisher(for: \.timeControlStatus).values where status == .playing {
                            started = true
                            break
                        }
                    }
                    if viaRelay != nil, let first = p.currentItem {
                        for await status in first.publisher(for: \.status).values where status == .failed {
                            let at = p.currentTime()
                            p.replaceCurrentItem(with: AVPlayerItem(url: direct))
                            await p.seek(to: at)
                            p.play()
                            break
                        }
                    }
                }
            } catch {
                if !error.isCancellation { self.error = error.localizedDescription }
            }
        }
    }
}

// 视频的第一帧大图：服务端截的（最长边 1600）先用缩略图垫着，加载好了换上；中间转圈表示视频还在加载
private struct VideoPoster: View {
    let item: CloudItem
    let url: URL?

    var body: some View {
        ZStack {
            Color.black
            if let url {
                AsyncImage(url: url) { phase in
                    if let image = phase.image {
                        image.resizable().scaledToFit()
                    } else {
                        Thumb(item: item).scaledToFit()
                    }
                }
            } else {
                Thumb(item: item).scaledToFit()
            }
            ProgressView().tint(.white).controlSize(.large)
        }
    }
}

// 分享链接：文件默认生成直链（别人点开就直接下载，不用打开分享页、不要提取码），
// 也可以改成分享页链接（可设提取码，文件夹只能用这种）。有效期可选，生成后复制或发出去。
struct ShareLinkSheet: View {
    let item: CloudItem

    enum Kind: Hashable { case direct, page }

    @Environment(\.dismiss) private var dismiss
    @State private var kind: Kind
    @State private var days = 7
    @State private var usePassword = true
    @State private var password = String((0..<4).map { _ in "abcdefghjkmnpqrstuvwxyz23456789".randomElement()! })
    @State private var share: CloudShare?
    @State private var error = ""
    @State private var busy = false
    @State private var copied = false

    init(item: CloudItem) {
        self.item = item
        _kind = State(initialValue: item.isFolder ? .page : .direct)
    }

    private var text: String {
        guard let share else { return "" }
        if kind == .direct { return Cloud.shared.directURL(share, name: item.name) }
        let url = Cloud.shared.shareURL(share)
        return usePassword ? "\(url) 提取码：\(password)" : url
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    LabeledContent("分享", value: item.name)
                    if !item.isFolder {
                        Picker("链接", selection: $kind) {
                            Text("直链").tag(Kind.direct)
                            Text("分享页").tag(Kind.page)
                        }
                        .pickerStyle(.segmented)
                    }
                    Picker("有效期", selection: $days) {
                        Text("1 天").tag(1)
                        Text("7 天").tag(7)
                        Text("30 天").tag(30)
                        Text("永久").tag(0)
                    }
                    .pickerStyle(.segmented)
                    if kind == .page {
                        Toggle("需要提取码", isOn: $usePassword)
                        if usePassword { TextField("提取码", text: $password).textInputAutocapitalization(.never) }
                    }
                } footer: {
                    if share == nil {
                        Text(kind == .direct ? "直链：别人点开就直接下载，浏览器、下载工具都能用，不需要提取码。"
                                             : "分享页：别人打开网页看、下载，可以设提取码。")
                    }
                }
                .disabled(share != nil)
                if let share {
                    Section {
                        Text(text).font(.footnote.monospaced()).textSelection(.enabled)
                        Button(copied ? "已复制" : (kind == .direct || !usePassword ? "复制链接" : "复制链接和提取码"),
                               systemImage: copied ? "checkmark" : "doc.on.doc") {
                            UIPasteboard.general.string = text
                            copied = true
                        }
                        ShareLink(item: text) { Label("发给…", systemImage: "square.and.arrow.up") }
                    } footer: {
                        Text(share.expiresAt.map { "\($0.formatted(date: .abbreviated, time: .omitted)) 失效。" } ?? "永久有效。")
                            + Text("可以在「我的 → 分享的链接」里随时取消。")
                    }
                } else {
                    Section {
                        Button(busy ? "正在生成…" : (kind == .direct ? "生成直链" : "生成链接")) { Task { await create() } }.disabled(busy)
                    } footer: {
                        if !error.isEmpty { Text(error).foregroundStyle(.red) }
                    }
                }
            }
            .navigationTitle(kind == .direct ? "分享直链" : "分享链接")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { Button("完成") { dismiss() } }
        }
        .presentationDetents([.medium, .large])
    }

    private func create() async {
        busy = true
        defer { busy = false }
        do {
            let pw = kind == .page && usePassword ? password : ""
            share = try await Cloud.shared.createShare(item, days: days, password: pw)
            if kind == .direct { // 生成好就复制，少点一下
                UIPasteboard.general.string = text
                copied = true
            }
        } catch {
            self.error = error.localizedDescription
        }
    }
}

// 下载原文件存进手机的「照片」
enum MediaSaver {
    @MainActor
    static func save(_ item: CloudItem, progress: @escaping @MainActor (Double) -> Void = { _ in }) async throws {
        let file = try await Cloud.shared.download(item, progress: progress)
        defer { try? FileManager.default.removeItem(at: file.deletingLastPathComponent()) }
        try await PHPhotoLibrary.shared().performChanges {
            let req = PHAssetCreationRequest.forAsset()
            req.addResource(with: item.isVideo ? .video : .photo, fileURL: file, options: nil)
        }
    }
}

// 看大图时提前取好的左右两张照片（地址和大图）。只留最近 12 张，内存紧张时系统会自己清掉。
// 视频不提前取（太大，也不会马上播）。开了格子口令时服务端不给提前取，照旧滑到了再取。
@MainActor
final class ViewerCache {
    static let shared = ViewerCache()

    private var links: [String: FileLink] = [:]
    private var order: [String] = []
    private let images: NSCache<NSString, UIImage> = {
        let c = NSCache<NSString, UIImage>()
        c.countLimit = 12
        return c
    }()
    private var busy: Set<String> = []
    private var refused = Date.distantPast // 服务端说不给提前取（格子口令）：10 分钟内不再问

    func image(_ id: String) -> UIImage? { images.object(forKey: id as NSString) }
    func link(_ id: String) -> FileLink? { links[id] }

    func prefetch(_ item: CloudItem) {
        guard !item.isVideo, !item.isFolder, image(item.id) == nil, !busy.contains(item.id),
              Date().timeIntervalSince(refused) > 600 else { return }
        busy.insert(item.id)
        Task {
            defer { busy.remove(item.id) }
            do {
                let l = try await Cloud.shared.prefetchLink(for: item)
                guard let url = Cloud.shared.absolute(l.preview ?? l.url) else { return }
                let (data, resp) = try await URLSession.shared.data(from: url)
                guard (resp as? HTTPURLResponse)?.statusCode == 200,
                      let img = await Task.detached(priority: .utility, operation: { UIImage(data: data)?.preparingForDisplay() }).value
                else { return }
                NetMeter.shared.received(Int64(data.count))
                images.setObject(img, forKey: item.id as NSString)
                links[item.id] = l
                order.append(item.id)
                if order.count > 24 { links[order.removeFirst()] = nil }
            } catch CloudError.api(let code, _) where code == "no_prefetch" {
                refused = Date()
            } catch {}
        }
    }
}
