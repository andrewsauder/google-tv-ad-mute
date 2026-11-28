package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testdata/netflix-vda-lines.txt holds the VDA lines of the captures
// netflix-20261128-1336 and netflix-20261128-1347 that are less than 1.5
// seconds from a size change. Those are the only size changes in the
// captures. The captures used the "logcat -v time" format. The device command
// uses "-v epoch", so the tests turn each time into epoch seconds.
//
// The first capture holds an ad break at the start of a new playback, with
// one dip at its end. The second capture holds an ad break in the middle of
// the episode, with one dip at its start and one dip at its end.

// netflixRegex is the -e pattern of netflixCommand, which logcat applies on
// the device.
func netflixRegex(t *testing.T) *regexp.Regexp {
	t.Helper()
	i := strings.Index(netflixCommand, "-e '")
	if i < 0 {
		t.Fatal("netflixCommand has no -e pattern")
	}
	j := strings.Index(netflixCommand[i+4:], "'")
	if j < 0 {
		t.Fatal("netflixCommand has no end to its -e pattern")
	}
	return regexp.MustCompile(netflixCommand[i+4 : i+4+j])
}

// netflixOutput builds the output of netflixCommand at the time now, while
// Netflix plays. The tag filter "-s VDA" keeps only the VDA lines.
func netflixOutput(lines []logLine, re *regexp.Regexp, now time.Time) string {
	var b strings.Builder
	n := now.Unix()
	fmt.Fprintf(&b, "now=%d\n", n)
	from := time.Unix(n-360, 0)
	for _, l := range lines {
		if l.at.Before(from) || l.at.After(now) || !strings.HasPrefix(l.text, "I/VDA ") || !re.MatchString(l.text) {
			continue
		}
		fmt.Fprintf(&b, "%19d.%03d %s\n", l.at.Unix(), l.at.Nanosecond()/1e6, l.text)
	}
	return b.String()
}

func netflixAt(clock string) time.Time {
	t, err := time.Parse("2006-01-02 15:04:05.000", "2026-11-28 "+clock)
	if err != nil {
		panic(err)
	}
	return t
}

// The snapshot times and kinds come from times.txt of the captures. The
// paused snapshot is in TestNetflixAdPlayingEdges, because the device
// command prints nothing while Netflix is paused.
func TestNetflixSnapshots(t *testing.T) {
	lines := loadLog(t, "testdata/netflix-vda-lines.txt")
	re := netflixRegex(t)
	for _, c := range []struct {
		name, clock string
		ad          bool
	}{
		// netflix-20261128-1336
		{"show1", "13:36:12.000", false},
		{"ad1", "13:41:10.000", false}, // ad break before the episode: not muted
		{"show2", "13:41:41.000", false},
		// netflix-20261128-1347
		{"show1", "13:47:30.000", false},
		{"ad1", "13:58:18.000", true},
		{"ad2", "13:58:34.000", true},
		{"ad3", "13:59:04.000", true},
		{"show2", "13:59:35.000", false},
	} {
		if got := netflixAdPlaying(netflixOutput(lines, re, netflixAt(c.clock))); got != c.ad {
			t.Errorf("%s at %s: ad=%v, want %v", c.name, c.clock, got, c.ad)
		}
	}
}

// Readings every 500 ms over both captures must change state only at the
// start and at the end of the mid-episode ad break.
func TestNetflixTimeline(t *testing.T) {
	lines := loadLog(t, "testdata/netflix-vda-lines.txt")
	re := netflixRegex(t)
	for _, c := range []struct {
		name, from, to string
		want           []string
	}{
		// The ad break starts with the playback, so ad-mute does not mute it.
		// The dip at 13:41:39.640 ends it. The capture ends with a pause at
		// 13:41:56.
		{"netflix-20261128-1336", "13:36:11.000", "13:41:56.000", nil},
		{"netflix-20261128-1347", "13:47:29.000", "13:59:44.000", []string{
			"13:58:18.0 ad=true",  // dip from 13:58:17.019 to 13:58:17.853
			"13:59:34.0 ad=false", // dip from 13:59:33.011 to 13:59:33.928
		}},
	} {
		var got []string
		ad := false
		for now := netflixAt(c.from); !now.After(netflixAt(c.to)); now = now.Add(500 * time.Millisecond) {
			if v := netflixAdPlaying(netflixOutput(lines, re, now)); v != ad {
				ad = v
				got = append(got, fmt.Sprintf("%s ad=%v", now.Format("15:04:05.0"), v))
			}
		}
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s state changes:\n%s\nwant:\n%s", c.name, strings.Join(got, "\n"), strings.Join(c.want, "\n"))
		}
	}
}

// vda builds a size change line in the "-v epoch" format of the device.
func vda(at float64, id, from, to string) string {
	return fmt.Sprintf("%15.3f   415  9614 I VDA     : [0##%s]\"[NeedResolutionChange] dpb(16->16),size(%s->%s)\"\n",
		at, id, from, to)
}

// dip builds the two lines of a dip that ends at the time at.
func dip(at float64, id string) string {
	return vda(at-0.9, id, "1920x1080", "480x270") + vda(at, id, "480x270", "1920x1080")
}

func TestNetflixAdPlayingEdges(t *testing.T) {
	start := func(at float64, id string) string { return vda(at, id, "0x0", "1920x1080") }
	for _, c := range []struct {
		name, out string
		ad        bool
	}{
		{"Netflix not playing", "", false},
		{"no size changes", "now=1000\n", false},
		{"no device time", dip(990, "233"), false},
		{"dip starts a break", "now=1000\n--------- beginning of main\n" + dip(990, "233"), true},
		{"break past the limit", "now=1000\n" + dip(819, "233"), false},
		{"second dip ends the break", "now=1000\n" + dip(900, "233") + dip(990, "233"), false},
		{"drop longer than a dip", "now=1000\n" + vda(985, "233", "1920x1080", "480x270") + vda(990, "233", "480x270", "1920x1080"), false},
		{"drop with no return", "now=1000\n" + vda(990, "233", "1920x1080", "480x270"), false},
		{"rise and fall", "now=1000\n" + vda(989, "233", "480x270", "1920x1080") + vda(990, "233", "1920x1080", "480x270"), false},
		{"dip of an older decoder", "now=1000\n" + dip(990, "229") + start(995, "233"), false},
		{"dip soon after the playback start", "now=1000\n" + start(900, "233") + dip(990, "233"), false},
		{"dip long after the playback start", "now=1000\n" + start(700, "233") + dip(990, "233"), true},
		{"dip soon after the dip of an ad break before the episode", "now=1000\n" + start(700, "233") + dip(850, "233") + dip(990, "233"), false},
		{"next break after a missed end dip", "now=1000\n" + dip(600, "233") + dip(990, "233"), true},
	} {
		if got := netflixAdPlaying(c.out); got != c.ad {
			t.Errorf("%s: ad=%v, want %v", c.name, got, c.ad)
		}
	}
}

func TestNetflixCommand(t *testing.T) {
	window := fmt.Sprintf("$((n-%d))", int(2*netflixMaxBreak.Seconds()))
	for _, part := range []string{"package=" + netflixPackage, "grep -q 'state=PLAYING' || exit 0", window} {
		if !strings.Contains(netflixCommand, part) {
			t.Errorf("netflixCommand has no %q: %s", part, netflixCommand)
		}
	}
	if d := newDetector(netflixPackage); d.command != netflixCommand || d.onScreen != nil {
		t.Errorf("Netflix does not use the log command: %q", d.command)
	}
}
