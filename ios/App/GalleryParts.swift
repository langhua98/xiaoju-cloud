import SwiftUI

// 照片网格的零件：标题、「年 / 月」格子、右边的时间轴；看大图时的信息卡。

struct GalleryTitle: ViewModifier {
    let title: String
    let subtitle: String
    let hidden: Bool

    func body(content: Content) -> some View {
        if hidden {
            content
        } else {
            content.navigationTitle(title).navigationSubtitle(subtitle)
        }
    }
}

// 「年」：每年一张封面；「月」：按年分组，每个月一张封面。点年进月，点月跳到那个月的照片
struct PeriodGrid: View {
    let timeline: Timeline
    let years: Bool
    let focusYear: Int?
    let onPick: (Timeline.Month) -> Void

    private var groups: [(year: Int, months: [Timeline.Month])] {
        Dictionary(grouping: timeline.months, by: \.year).map { (year: $0.key, months: $0.value) }.sorted { $0.year > $1.year }
    }

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                if years {
                    LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 12), count: 2), spacing: 12) {
                        ForEach(groups, id: \.year) { g in
                            card(String(g.year), count: g.months.reduce(0) { $0 + $1.count }, cover: g.months[0], big: true)
                        }
                    }
                    .padding(16)
                } else {
                    LazyVStack(alignment: .leading, spacing: 10) {
                        ForEach(groups, id: \.year) { g in
                            Text("\(String(g.year))年").font(.title3.bold()).padding(.top, 8).id(g.year)
                            LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 8), count: 3), spacing: 8) {
                                ForEach(g.months) { m in card("\(m.month)月", count: m.count, cover: m, big: false) }
                            }
                        }
                    }
                    .padding(.horizontal, 16).padding(.bottom, 16)
                }
            }
            .onAppear {
                if !years, let focusYear { proxy.scrollTo(focusYear, anchor: .top) }
            }
        }
        .id(years) // 年、月各用各的滚动位置
    }

    private func card(_ title: String, count: Int, cover: Timeline.Month, big: Bool) -> some View {
        Button { onPick(cover) } label: {
            CoverImage(path: cover.cover)
                .aspectRatio(1, contentMode: .fit)
                .overlay {
                    LinearGradient(colors: [.black.opacity(0.45), .clear], startPoint: .top, endPoint: .center)
                }
                .overlay(alignment: .topLeading) {
                    VStack(alignment: .leading, spacing: 0) {
                        Text(title).font(big ? .title2.bold() : .headline)
                        Text("\(count.formatted()) 张").font(.caption)
                    }
                    .foregroundStyle(.white).padding(10)
                }
                .clipShape(RoundedRectangle(cornerRadius: big ? 18 : 12, style: .continuous))
        }
        .buttonStyle(.plain)
    }
}

// 右边的时间轴：按住上下拖，气泡显示拖到哪个月，松手跳过去
struct TimeScrubber: View {
    let months: [Timeline.Month] // 新的在前
    @Binding var dragging: Bool
    let onJump: (Timeline.Month) -> Void

    @State private var index = 0

    // 每年在轴上的位置（0…1），太挤的不写
    private func labels(height: CGFloat) -> [(year: Int, y: CGFloat)] {
        var out: [(year: Int, y: CGFloat)] = []
        for (i, m) in months.enumerated() where i == 0 || months[i - 1].year != m.year {
            let y = (CGFloat(i) + 0.5) / CGFloat(months.count) * height
            if let last = out.last, y - last.y < 20 { continue }
            out.append((m.year, y))
        }
        return out
    }

    var body: some View {
        GeometryReader { geo in
            let h = geo.size.height
            ZStack(alignment: .topTrailing) {
                ZStack(alignment: .top) {
                    Color.clear
                    ForEach(labels(height: h), id: \.year) { l in
                        Text(String(l.year)).font(.system(size: 11, weight: .bold)).monospacedDigit()
                            .foregroundStyle(dragging && months[index].year == l.year ? Color.brand : Color.secondary)
                            .position(x: 19, y: min(max(l.y, 14), h - 14))
                    }
                }
                .frame(width: 38, height: h)
                .glassEffect(.regular, in: .capsule)
                .contentShape(Rectangle())
                .gesture(
                    DragGesture(minimumDistance: 0)
                        .onChanged { v in
                            let i = min(max(Int(v.location.y / h * CGFloat(months.count)), 0), months.count - 1)
                            if !dragging || i != index { UISelectionFeedbackGenerator().selectionChanged() }
                            index = i
                            dragging = true
                        }
                        .onEnded { _ in
                            dragging = false
                            onJump(months[index])
                        }
                )
                if dragging {
                    Text(months[index].title).font(.subheadline.bold()).foregroundStyle(Color.brand).monospacedDigit()
                        .padding(.horizontal, 12).padding(.vertical, 7)
                        .glassEffect(.regular, in: .capsule)
                        .offset(x: -46, y: min(max((CGFloat(index) + 0.5) / CGFloat(months.count) * h - 16, 0), h - 34))
                        .allowsHitTesting(false)
                }
            }
            .frame(maxWidth: .infinity, alignment: .trailing)
        }
        .padding(.vertical, 24).padding(.trailing, 5)
        // 只有轴那一条接手势，左边照片照常点、滑
        .frame(width: 180)
        .accessibilityHidden(true)
    }
}

// 看大图时上滑出来的信息卡：文件名、大小、在哪个文件夹，拍摄地，哪台设备，自动标签（点一个看同类）
struct InfoSheet: View {
    let item: CloudItem
    let info: FileInfo?
    let onTag: (String) -> Void

    private func names(_ kind: String) -> [String] { info?.tags.filter { $0.kind == kind }.map(\.name) ?? [] }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                VStack(alignment: .leading, spacing: 3) {
                    Text(item.name).font(.title3.bold()).lineLimit(2)
                    Text([sizeText(item.size), info.map { "在「\($0.folder.isEmpty ? "全部文件" : $0.folder.replacingOccurrences(of: "/", with: " / "))」" }]
                        .compactMap { $0 }.joined(separator: " · "))
                        .font(.footnote).foregroundStyle(.secondary)
                }
                row("calendar", item.date.formatted(.dateTime.locale(Locale(identifier: "zh_CN")).year().month().day().weekday(.wide).hour().minute()),
                    item.takenAt == nil ? "上传时间（没有拍摄时间）" : "拍摄时间")
                let places = names("place")
                if let last = places.last {
                    row("mappin.and.ellipse", places.count > 1 ? places.dropFirst().joined(separator: " ") : last, places.count > 1 ? places[0] : "拍摄地")
                }
                let devices = names("device").filter { $0 != "自拍" }
                if !devices.isEmpty {
                    row("camera", devices.joined(separator: " · "), names("device").contains("自拍") ? "前置镜头（自拍）" : "拍摄设备")
                }
                if let tags = info?.tags, !tags.isEmpty {
                    Text("标签").font(.subheadline.weight(.semibold)).foregroundStyle(.secondary)
                    FlowLayout(spacing: 8) {
                        ForEach(tags, id: \.self) { tag in
                            Button { onTag(tag.name) } label: { Chip(title: tag.name) }.buttonStyle(.plain)
                        }
                    }
                } else if info != nil {
                    Text("还没有标签").font(.footnote).foregroundStyle(.secondary)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(20)
        }
        .presentationDragIndicator(.visible)
    }

    private func row(_ symbol: String, _ title: String, _ sub: String) -> some View {
        HStack(spacing: 12) {
            IconTile(symbol: symbol, color: .folderTile, size: 36, glyph: .brand)
            VStack(alignment: .leading, spacing: 1) {
                Text(title).font(.subheadline.weight(.semibold))
                Text(sub).font(.caption).foregroundStyle(.secondary)
            }
        }
    }
}

// 从左往右排，放不下就换行
struct FlowLayout: Layout {
    var spacing: CGFloat = 8

    private func place(_ width: CGFloat, _ subviews: Subviews) -> (points: [CGPoint], size: CGSize) {
        var points: [CGPoint] = []
        var x: CGFloat = 0, y: CGFloat = 0, line: CGFloat = 0, widest: CGFloat = 0
        for v in subviews {
            let s = v.sizeThatFits(.unspecified)
            if x > 0 && x + s.width > width {
                x = 0
                y += line + spacing
                line = 0
            }
            points.append(CGPoint(x: x, y: y))
            x += s.width + spacing
            line = max(line, s.height)
            widest = max(widest, x - spacing)
        }
        return (points, CGSize(width: widest, height: y + line))
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        place(proposal.width ?? .infinity, subviews).size
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        for (v, p) in zip(subviews, place(bounds.width, subviews).points) {
            v.place(at: CGPoint(x: bounds.minX + p.x, y: bounds.minY + p.y), proposal: .unspecified)
        }
    }
}
