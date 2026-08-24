package olympus

import (
	"testing"
	"time"
)

// The want values below were produced by the Python implementation this package
// replaces, so the wire format stays byte-for-byte identical.
func TestPointToNMEA(t *testing.T) {
	utc := time.UTC
	plus2 := time.FixedZone("+02:00", 2*60*60)

	tests := []struct {
		name  string
		point Point
		want  string
	}{
		{
			name:  "positive lat/lon with tenths",
			point: Point{47.123456, 8.5, time.Date(2024, 6, 26, 21, 24, 35, 400000000, utc)},
			want: "$GPGGA,212435.4,4707.4074,N,00830.0000,E,1,00,00.00,0.0,M,0,M,0,*4d\r\n" +
				"$GPRMC,212435,A,4707.4074,N,00830.0000,E,000.0,000.0,260624,00,*12\r\n",
		},
		{
			name:  "southern/eastern hemisphere, single-digit checksum",
			point: Point{-33.8688, 151.2093, time.Date(2023, 1, 2, 3, 4, 5, 0, utc)},
			want: "$GPGGA,030405.0,3352.1280,S,15112.5580,E,1,00,00.00,0.0,M,0,M,0,*5f\r\n" +
				"$GPRMC,030405,A,3352.1280,S,15112.5580,E,000.0,000.0,020123,00,*2\r\n",
		},
		{
			name:  "null island",
			point: Point{0, 0, time.Date(2020, 12, 31, 23, 59, 59, 900000000, utc)},
			want: "$GPGGA,235959.9,0000.0000,N,00000.0000,E,1,00,00.00,0.0,M,0,M,0,*4a\r\n" +
				"$GPRMC,235959,A,0000.0000,N,00000.0000,E,000.0,000.0,311220,00,*1f\r\n",
		},
		{
			// 89.9999999 deg is 59.999994 minutes, which rounds to "60.0000" and
			// must carry into the degrees instead.
			name:  "minutes rounding rolls into the next degree",
			point: Point{89.9999999, -179.99999, time.Date(2021, 7, 4, 12, 0, 0, 0, utc)},
			want: "$GPGGA,120000.0,9000.0000,N,17959.9994,W,1,00,00.00,0.0,M,0,M,0,*54\r\n" +
				"$GPRMC,120000,A,9000.0000,N,17959.9994,W,000.0,000.0,040721,00,*b\r\n",
		},
		{
			name:  "west of Greenwich, sub-degree",
			point: Point{51.4778, -0.0015, time.Date(2022, 3, 1, 6, 7, 8, 500000000, utc)},
			want: "$GPGGA,060708.5,5128.6680,N,00000.0900,W,1,00,00.00,0.0,M,0,M,0,*53\r\n" +
				"$GPRMC,060708,A,5128.6680,N,00000.0900,W,000.0,000.0,010322,00,*b\r\n",
		},
		{
			name:  "tiny negatives keep their hemisphere",
			point: Point{-0.0001, -0.0001, time.Date(2022, 3, 1, 6, 7, 8, 0, utc)},
			want: "$GPGGA,060708.0,0000.0060,S,00000.0060,W,1,00,00.00,0.0,M,0,M,0,*44\r\n" +
				"$GPRMC,060708,A,0000.0060,S,00000.0060,W,000.0,000.0,010322,00,*19\r\n",
		},
		{
			name:  "non-UTC zone is converted",
			point: Point{47.5, 8.5, time.Date(2024, 6, 26, 23, 24, 35, 400000000, plus2)},
			want: "$GPGGA,212435.4,4730.0000,N,00830.0000,E,1,00,00.00,0.0,M,0,M,0,*4e\r\n" +
				"$GPRMC,212435,A,4730.0000,N,00830.0000,E,000.0,000.0,260624,00,*11\r\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := PointToNMEA(tc.point); got != tc.want {
				t.Errorf("PointToNMEA()\n got %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestChecksum(t *testing.T) {
	tests := []struct{ in, want string }{
		{"$GPGGA,1,2,3*", "4a"},
		{"GPRMC,A", "26"}, // no '$' prefix, no '*' terminator
		{"$X*", "58"},
		{"$GPGGA,212435.4,4707.4074,N,00830.0000,E,1,00,00.00,0.0,M,0,M,0,*", "4d"},
		{"$GPGGA,120000.0,9000.0000,N,17959.9994,W,1,00,00.00,0.0,M,0,M,0,*54", "54"}, // trailing cs ignored
	}
	for _, tc := range tests {
		if got := Checksum(tc.in); got != tc.want {
			t.Errorf("Checksum(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTrackToNMEA(t *testing.T) {
	points := []Point{
		{47.123456, 8.5, time.Date(2024, 6, 26, 21, 24, 35, 400000000, time.UTC)},
		{0, 0, time.Date(2020, 12, 31, 23, 59, 59, 900000000, time.UTC)},
	}
	want := PointToNMEA(points[0]) + PointToNMEA(points[1])
	if got := TrackToNMEA(points); got != want {
		t.Errorf("TrackToNMEA() = %q, want %q", got, want)
	}
	if got := TrackToNMEA(nil); got != "" {
		t.Errorf("TrackToNMEA(nil) = %q, want empty", got)
	}
}

func TestChunk(t *testing.T) {
	points := make([]Point, 5)
	tests := []struct {
		size int
		want []int // length of each chunk
	}{
		{1, []int{1, 1, 1, 1, 1}},
		{2, []int{2, 2, 1}},
		{5, []int{5}},
		{9, []int{5}},
		{0, []int{5}}, // a non-positive size means "one chunk"
	}
	for _, tc := range tests {
		got := chunk(points, tc.size)
		if len(got) != len(tc.want) {
			t.Fatalf("chunk(size=%d) produced %d chunks, want %d", tc.size, len(got), len(tc.want))
		}
		for i, c := range got {
			if len(c) != tc.want[i] {
				t.Errorf("chunk(size=%d)[%d] has %d points, want %d", tc.size, i, len(c), tc.want[i])
			}
		}
	}
	if got := chunk(nil, 3); len(got) != 0 {
		t.Errorf("chunk(nil, 3) = %v, want no chunks", got)
	}
}
