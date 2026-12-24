import MapKit
import SwiftUI

// 地图看照片：照片按拍摄坐标落在地图上，挨得近的聚成一叠（服务端聚，见 /api/map），数字是张数；放大散开，缩小合起来。
// 点一叠，这里的照片从底下拉出来，按月分开，地图还在上半截，可以接着点别的。顶上按年份筛，右上角切到城市列表。
// 用苹果自带的地图，照片和坐标不发给别的服务。
struct PhotoMapView: View {
    @State private var camera = MapCameraPosition.automatic
    @State private var region: MKCoordinateRegion?
    @State private var result: PhotoMapResult?
    @State private var years: [Int] = []
    @State private var year: Int?
    @State private var fitted = false // 第一次取到以后，把地图对准有照片的地方
    @State private var picked: PhotoMapResult.Cluster?
    @State private var pickedCell = 0.0
    @State private var tall = false // 照片拉到大半屏
    @State private var error = ""
    @State private var cities = false
    @State private var places: [TagCount] = []

    var body: some View {
        Group {
            if cities { cityList } else { map }
        }
        .navigationTitle("地点")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) {
                Picker("看法", selection: $cities) {
                    Text("地图").tag(false)
                    Text("城市").tag(true)
                }
                .pickerStyle(.segmented).frame(width: 150)
            }
        }
    }

    // MARK: 地图

    private var map: some View {
        GeometryReader { geo in
            ZStack(alignment: .bottom) {
                Map(position: $camera) {
                    ForEach(result?.clusters ?? []) { c in
                        Annotation(c.title, coordinate: CLLocationCoordinate2D(latitude: c.lat, longitude: c.lon), anchor: .bottom) {
                            Button { pick(c) } label: { pin(c) }.buttonStyle(.plain)
                        }
                    }
                }
                .mapStyle(.standard(pointsOfInterest: .excludingAll))
                .onMapCameraChange(frequency: .onEnd) { region = $0.region }
                if let picked {
                    panel(picked, height: geo.size.height * (tall ? 0.88 : 0.5))
                        .transition(.move(edge: .bottom))
                } else {
                    summary
                }
            }
        }
        .safeAreaInset(edge: .top) { yearChips }
        // 停下来（或换年份）后按看得见的范围重新聚
        .task(id: query) { await load() }
    }

    private func pin(_ c: PhotoMapResult.Cluster) -> some View {
        let on = picked?.id == c.id
        return VStack(spacing: -1) {
            CoverImage(path: c.cover)
                .frame(width: on ? 60 : 50, height: on ? 60 : 50)
                .clipShape(RoundedRectangle(cornerRadius: 13, style: .continuous))
                .overlay(RoundedRectangle(cornerRadius: 13, style: .continuous).stroke(on ? Color.brand : Color.white, lineWidth: 3))
                .overlay(alignment: .topTrailing) {
                    Text(c.count.formatted()).font(.caption2.bold()).monospacedDigit().foregroundStyle(.white)
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Color.brand, in: Capsule())
                        .overlay(Capsule().stroke(.white, lineWidth: 1.5))
                        .offset(x: 8, y: -8)
                }
            Image(systemName: "arrowtriangle.down.fill").font(.system(size: 9)).foregroundStyle(on ? Color.brand : Color.white)
        }
        .shadow(color: .black.opacity(0.25), radius: 4, y: 2)
        .accessibilityLabel("\(c.title) \(c.count) 张")
    }

    private var yearChips: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                Button { setYear(nil) } label: { Chip(title: "全部时间", on: year == nil) }
                ForEach(years, id: \.self) { y in
                    Button { setYear(y) } label: { Chip(title: "\(String(y))年", on: year == y) }
                }
            }
            .buttonStyle(.plain)
            .padding(.horizontal, 16).padding(.vertical, 8)
        }
    }

    // 没点开时底下一条：一共几个地方几张，没有拍摄地的点进去看
    @ViewBuilder
    private var summary: some View {
        if !error.isEmpty {
            Text(error).font(.footnote).padding(14).glassEffect(.regular, in: .rect(cornerRadius: 20)).padding(16)
        } else if let result {
            NavigationLink(value: AppNav.Route.library(.unlocated(year: year))) {
                HStack {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(result.located == 0 ? "还没有带拍摄地的照片" : "\(result.places) 个地方 · \(result.located.formatted()) 张")
                            .font(.subheadline.bold())
                        Text(result.unlocated == 0 ? "全都有拍摄地" : "还有 \(result.unlocated.formatted()) 张没有拍摄地")
                            .font(.caption).foregroundStyle(.secondary)
                    }
                    Spacer()
                    if result.unlocated > 0 {
                        Image(systemName: "chevron.right").font(.footnote.weight(.semibold)).foregroundStyle(.tertiary)
                    }
                }
                .padding(.horizontal, 16).padding(.vertical, 12)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(result.unlocated == 0)
            .glassEffect(.regular, in: .rect(cornerRadius: 20))
            .padding(.horizontal, 14).padding(.bottom, 10)
        }
    }

    private func panel(_ c: PhotoMapResult.Cluster, height: CGFloat) -> some View {
        VStack(spacing: 0) {
            VStack(spacing: 8) {
                Capsule().fill(Color.secondary.opacity(0.4)).frame(width: 38, height: 5)
                HStack {
                    VStack(alignment: .leading, spacing: 1) {
                        Text(c.title.isEmpty ? "这里" : c.title).font(.title3.bold())
                        Text("\(c.count.formatted()) 张").font(.caption).foregroundStyle(.secondary)
                    }
                    Spacer()
                    Button { withAnimation { picked = nil } } label: {
                        Image(systemName: "xmark.circle.fill").font(.title2).foregroundStyle(.secondary)
                    }
                    .accessibilityLabel("收起")
                }
            }
            .padding(.horizontal, 16).padding(.top, 8).padding(.bottom, 6)
            .contentShape(Rectangle())
            // 按住这一条往上拉到大半屏，往下拉收起来
            .gesture(DragGesture().onEnded { v in
                withAnimation {
                    if v.translation.height < -40 { tall = true }
                    if v.translation.height > 40 { if tall { tall = false } else { picked = nil } }
                }
            })
            ClusterGallery(filter: .cluster(c, cell: pickedCell, year: year)).id("\(c.id) \(year ?? 0)")
        }
        .frame(height: height)
        .background(Color(UIColor.systemBackground), in: UnevenRoundedRectangle(topLeadingRadius: 28, topTrailingRadius: 28))
        .shadow(color: .black.opacity(0.15), radius: 12, y: -2)
    }

    private func pick(_ c: PhotoMapResult.Cluster) {
        pickedCell = result?.cell ?? 0
        withAnimation {
            picked = c
            // 挪到上半截中间，不被照片盖住；缩放不变，免得这一叠散开
            if let region {
                let center = CLLocationCoordinate2D(latitude: max(-85, c.lat - region.span.latitudeDelta * 0.22), longitude: c.lon)
                camera = .region(MKCoordinateRegion(center: center, span: region.span))
            }
        }
    }

    private func setYear(_ y: Int?) {
        picked = nil
        year = y
    }

    // MARK: 取数据

    // 两叠之间大约隔 1/6 屏宽；范围往外多取一圈，稍微拖动时边上不会空着。第一次还不知道范围：先按全球取
    private var query: [String: String] {
        var q: [String: String] = [:]
        if let year { q["year"] = String(year) }
        guard fitted, let r = region else {
            q["cell"] = "8"
            return q
        }
        let cell = max(r.span.longitudeDelta / 6, 0.0001)
        q["cell"] = String(pow(2, log2(cell).rounded()))
        let lat = r.span.latitudeDelta * 0.7, lon = r.span.longitudeDelta * 0.7
        q["south"] = String(max(-90, r.center.latitude - lat))
        q["north"] = String(min(90, r.center.latitude + lat))
        if lon < 180 {
            let west = r.center.longitude - lon, east = r.center.longitude + lon
            q["west"] = String(west < -180 ? west + 360 : west)
            q["east"] = String(east > 180 ? east - 360 : east)
        }
        return q
    }

    private func load() async {
        try? await Task.sleep(for: .milliseconds(150))
        guard !Task.isCancelled else { return }
        do {
            let r = try await Cloud.shared.photoMap(query)
            guard !Task.isCancelled else { return }
            result = r
            years = r.years
            if !fitted {
                fit(r.clusters)
                fitted = true
            }
            error = ""
        } catch {
            if !error.isCancellation { self.error = Cloud.explain(error) }
        }
    }

    // 正好放得下所有照片
    private func fit(_ clusters: [PhotoMapResult.Cluster]) {
        let lats = clusters.map(\.lat), lons = clusters.map(\.lon)
        guard let south = lats.min(), let north = lats.max(), let west = lons.min(), let east = lons.max() else { return }
        camera = .region(MKCoordinateRegion(
            center: CLLocationCoordinate2D(latitude: (south + north) / 2, longitude: (west + east) / 2),
            span: MKCoordinateSpan(latitudeDelta: min(max((north - south) * 1.4, 0.5), 150), longitudeDelta: min(max((east - west) * 1.4, 0.5), 340))))
    }

    // MARK: 城市列表

    private var cityList: some View {
        List(places) { t in
            NavigationLink(value: AppNav.Route.library(.tag(t.name))) {
                HStack(spacing: 12) {
                    CoverImage(path: t.cover).frame(width: 48, height: 48).clipShape(RoundedRectangle(cornerRadius: 10, style: .continuous))
                    VStack(alignment: .leading, spacing: 2) {
                        Text(t.name).font(.body.weight(.semibold))
                        Text(t.countText).font(.caption).foregroundStyle(.secondary)
                    }
                }
            }
        }
        .listStyle(.plain)
        .overlay {
            if places.isEmpty { Text(error.isEmpty ? "还没有带拍摄地的照片" : error).font(.callout).foregroundStyle(.secondary) }
        }
        .task {
            do { places = try await Cloud.shared.tags().filter { $0.kind == "place" } } catch {
                if !error.isCancellation { self.error = Cloud.explain(error) }
            }
        }
    }
}

// 点开的那一叠照片
private struct ClusterGallery: View {
    @StateObject private var feed: GalleryFeed

    init(filter: LibraryFilter) {
        _feed = StateObject(wrappedValue: GalleryFeed(filter: filter))
    }

    var body: some View {
        FeedGallery(feed: feed, title: "", emptyText: "这里的照片已经不在了", embedded: true, byMonth: true)
    }
}
