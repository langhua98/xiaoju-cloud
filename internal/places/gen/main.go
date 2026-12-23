//go:build ignore

// 从 GeoNames（https://www.geonames.org，CC BY 4.0）的导出文件生成 places.tsv.gz（离线把经纬度换成地名用）。
//
//	cd /tmp/geo && curl -O https://download.geonames.org/export/dump/{cities15000.zip,countryInfo.txt,admin1CodesASCII.txt,alternateNamesV2.zip}
//	unzip cities15000.zip && unzip alternateNamesV2.zip
//	go run ./internal/places/gen/main.go /tmp/geo
//
// 输出三段，每行用 tab 分隔：
//
//	C 国家代码 名字
//	A 国家代码.一级行政区代码 名字
//	P 纬度×1e4 经度×1e4 名字 国家代码 一级行政区代码
//
// 名字有简体中文的用中文（zh-CN > zh-Hans > zh-SG > zh 里标了首选的 > 其他 zh），没有的用英文。
package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	dir := os.Args[1]
	type want struct{ kind, key string }
	wanted := map[string]want{} // geonameid -> 用在哪
	english := map[string]string{}

	var countries, admins []string
	eachLine(filepath.Join(dir, "countryInfo.txt"), func(f []string) {
		if len(f) < 17 || strings.HasPrefix(f[0], "#") {
			return
		}
		countries = append(countries, f[0])
		english["C"+f[0]] = f[4]
		wanted[f[16]] = want{"C", f[0]}
	})
	eachLine(filepath.Join(dir, "admin1CodesASCII.txt"), func(f []string) {
		if len(f) < 4 {
			return
		}
		admins = append(admins, f[0])
		english["A"+f[0]] = f[1]
		wanted[f[3]] = want{"A", f[0]}
	})
	type city struct {
		id, name, cc, admin string
		lat, lon            float64
	}
	var cities []city
	eachLine(filepath.Join(dir, "cities15000.txt"), func(f []string) {
		lat, _ := strconv.ParseFloat(f[4], 64)
		lon, _ := strconv.ParseFloat(f[5], 64)
		cities = append(cities, city{f[0], f[1], f[8], f[10], lat, lon})
		wanted[f[0]] = want{"P", f[0]}
	})

	best := map[string]string{}
	rank := map[string]int{}
	eachLine(filepath.Join(dir, "alternateNamesV2.txt"), func(f []string) {
		if len(f) < 8 {
			return
		}
		w, ok := wanted[f[1]]
		if !ok || f[6] == "1" || f[7] == "1" { // 口语、历史名不要
			return
		}
		r := 0
		switch f[2] {
		case "zh-CN":
			r = 50
		case "zh-Hans":
			r = 40
		case "zh-SG":
			r = 30
		case "zh":
			r = 10
			if f[4] == "1" {
				r = 20
			}
		default:
			return
		}
		if f[5] == "1" { // 简称（国家：“日本”而不是“日本国”）
			r += 5
		}
		key := w.kind + w.key
		if r > rank[key] {
			rank[key], best[key] = r, strings.TrimSpace(f[3])
		}
	})
	name := func(key, fallback string) string {
		if n := best[key]; n != "" {
			return n
		}
		return fallback
	}

	out, err := os.Create("internal/places/places.tsv.gz")
	check(err)
	gz, _ := gzip.NewWriterLevel(out, gzip.BestCompression)
	bw := bufio.NewWriter(gz)
	for _, cc := range countries {
		fmt.Fprintf(bw, "C\t%s\t%s\n", cc, name("C"+cc, english["C"+cc]))
	}
	for _, a := range admins {
		fmt.Fprintf(bw, "A\t%s\t%s\n", a, name("A"+a, english["A"+a]))
	}
	for _, c := range cities {
		fmt.Fprintf(bw, "P\t%d\t%d\t%s\t%s\t%s\n", int(math.Round(c.lat*1e4)), int(math.Round(c.lon*1e4)),
			name("P"+c.id, c.name), c.cc, c.admin)
	}
	check(bw.Flush())
	check(gz.Close())
	check(out.Close())
	fmt.Println(len(countries), "countries,", len(admins), "admin1,", len(cities), "cities")
}

func eachLine(path string, fn func([]string)) {
	f, err := os.Open(path)
	check(err)
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		fn(strings.Split(sc.Text(), "\t"))
	}
	check(sc.Err())
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}
