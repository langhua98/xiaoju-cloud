// Package places 离线把经纬度换成地名（国家、一级行政区、城市），照片自动打地点标签用，不联网查。
//
// 数据来自 GeoNames（https://www.geonames.org，CC BY 4.0）：人口 1.5 万以上的约 3.4 万个城市，
// 有简体中文名的用中文，没有的用英文。重新生成见 gen/main.go。
package places

import (
	"bufio"
	"bytes"
	"compress/gzip"
	_ "embed"
	"math"
	"strconv"
	"strings"
	"sync"
)

//go:embed places.tsv.gz
var data []byte

// Place 是一个拍摄地。离最近的城市太远（海上、荒野）时只有国家和省，或者什么都没有。
type Place struct {
	Country string // 日本
	Region  string // 京都府
	City    string // 京都
}

const (
	cityKm   = 30  // 最近的城市在这么近以内才算在这个城市
	regionKm = 150 // 这么近以内只认国家和省
)

type city struct {
	lat, lon float64
	name     string
	cc       string
	region   string // 国家代码.一级行政区代码
}

var (
	once      sync.Once
	cities    []city
	countries map[string]string
	regions   map[string]string
)

func load() {
	countries, regions = map[string]string{}, map[string]string{}
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return
	}
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		switch {
		case f[0] == "C" && len(f) == 3:
			countries[f[1]] = f[2]
		case f[0] == "A" && len(f) == 3:
			regions[f[1]] = f[2]
		case f[0] == "P" && len(f) == 6:
			lat, e1 := strconv.Atoi(f[1])
			lon, e2 := strconv.Atoi(f[2])
			if e1 == nil && e2 == nil {
				cities = append(cities, city{float64(lat) / 1e4, float64(lon) / 1e4, f[3], f[4], f[4] + "." + f[5]})
			}
		}
	}
}

// Lookup 找离 (lat, lon) 最近的城市。ok 为 false 时附近没有认得的地方。
func Lookup(lat, lon float64) (p Place, ok bool) {
	once.Do(load)
	best, bestKm := -1, math.Inf(1)
	for i := range cities {
		if d := distanceKm(lat, lon, cities[i].lat, cities[i].lon); d < bestKm {
			best, bestKm = i, d
		}
	}
	if best < 0 || bestKm > regionKm {
		return Place{}, false
	}
	c := cities[best]
	p = Place{Country: countries[c.cc], Region: regions[c.region]}
	if bestKm <= cityKm {
		p.City = c.name
	}
	if p.City != "" && strings.TrimSuffix(p.Region, "市") == p.City { // 北京、新加坡这种城市就是一级行政区
		p.Region = ""
	}
	return p, p.Country != ""
}

// distanceKm 两点间的大圆距离（haversine）。
func distanceKm(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371
	rad := math.Pi / 180
	dLat, dLon := (lat2-lat1)*rad, (lon2-lon1)*rad
	a := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(a)))
}
