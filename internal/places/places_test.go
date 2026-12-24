package places

import "testing"

func TestLookup(t *testing.T) {
	cases := []struct {
		lat, lon float64
		want     Place
	}{
		{35.0116, 135.7681, Place{"日本", "京都府", "京都"}},             // 京都市中心
		{39.9042, 116.4074, Place{"中国", "", "北京"}},                // 北京（直辖市，省和城市同名时只留城市）
		{35.9132, -79.0558, Place{"美国", "北卡罗来纳州", "Chapel Hill"}}, // 没有中文名的用英文
	}
	for _, c := range cases {
		got, ok := Lookup(c.lat, c.lon)
		if !ok || got != c.want {
			t.Errorf("Lookup(%v, %v) = %+v, %v; want %+v", c.lat, c.lon, got, ok, c.want)
		}
	}
	if p, ok := Lookup(0, -140); ok { // 太平洋中间
		t.Errorf("Lookup(ocean) = %+v, want nothing", p)
	}
}
