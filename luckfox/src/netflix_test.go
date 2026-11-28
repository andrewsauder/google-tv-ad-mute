package main

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// testdata/netflix-vda-lines.txt holds the VDA lines of four captures that
// are less than 1.5 seconds from a size change. Those are the only size
// changes in the captures. The captures used the "logcat -v time" format.
// The device command uses "-v epoch", so the tests turn each time into epoch
// seconds.
//
//   - netflix-20261128-1336: the next episode starts with an ad break, and a
//     dip ends it.
//   - netflix-20261128-1347: an ad break in the middle of the episode, with
//     a dip at its start and a dip at its end.
//   - netflix-20261128-1510: an episode starts from the menu with an ad
//     break, and a dip ends it.
//   - netflix-20261128-1511: the same episode resumes at 39 seconds, with no
//     ad first.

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

// netflixPlaybackLine builds the PlaybackState line of the Netflix media
// session, as the box prints it.
func netflixPlaybackLine(posMs, updatedMs int64) string {
	return fmt.Sprintf("state=PlaybackState {state=PLAYING(3), position=%d, buffered position=0, speed=1.0, "+
		"updated=%d, actions=1049466, custom actions=[], active item id=-1, error=null}\n", posMs, updatedMs)
}

// netflixUptimeBase is the time when the box of the tests started.
var netflixUptimeBase = netflixAt("00:00:00.000")

// netflixOutput builds the output of netflixCommand at the time now, while
// Netflix plays at the position posMs. The media session updated the
// position at the time now. The tag filter "-s VDA" keeps only the VDA lines.
func netflixOutput(lines []logLine, re *regexp.Regexp, now time.Time, posMs int64) string {
	var b strings.Builder
	n := now.Unix()
	upMs := now.Sub(netflixUptimeBase).Milliseconds()
	fmt.Fprintf(&b, "now=%d\nup=%d.%02d\n", n, upMs/1000, upMs%1000/10)
	b.WriteString(netflixPlaybackLine(posMs, upMs))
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
		posMs       int64 // position in the media session of the snapshot
		ad          bool
	}{
		// netflix-20261128-1336
		{"show1", "13:36:12.000", 1027644, false},
		{"ad1", "13:41:10.000", 2251, true}, // ad break before the episode
		{"show2", "13:41:41.000", 32266, false},
		// netflix-20261128-1347
		{"show1", "13:47:30.000", 371860, false},
		{"ad1", "13:58:18.000", 1019978, true},
		{"ad2", "13:58:34.000", 1036251, true},
		{"ad3", "13:59:04.000", 1065171, true},
		{"show2", "13:59:35.000", 1096068, false},
		// netflix-20261128-1510
		{"ad1", "15:10:15.000", 364, true}, // ad break before the episode
		{"ad2", "15:10:39.000", 24138, true},
		{"show1", "15:10:47.000", 32514, false},
		// netflix-20261128-1511
		{"show1", "15:11:40.000", 39020, false}, // resumed, no ad first
	} {
		if got := netflixAdPlaying(netflixOutput(lines, re, netflixAt(c.clock), c.posMs)); got != c.ad {
			t.Errorf("%s at %s: ad=%v, want %v", c.name, c.clock, got, c.ad)
		}
	}
}

// netflixPosition gives the position in milliseconds at the time now, for a
// playback that was at posMs at the time clock.
func netflixPosition(now time.Time, clock string, posMs int64) int64 {
	return max(0, posMs+now.Sub(netflixAt(clock)).Milliseconds())
}

// Readings every 500 ms over each capture must change state only at the
// start and at the end of each ad break. The position comes from a snapshot
// of the capture.
func TestNetflixTimeline(t *testing.T) {
	lines := loadLog(t, "testdata/netflix-vda-lines.txt")
	re := netflixRegex(t)
	for _, c := range []struct {
		name, from, to string
		position       func(now time.Time) int64
		want           []string
	}{
		// The capture ends with a pause at 13:41:56.
		{"netflix-20261128-1336", "13:36:11.000", "13:41:56.000", func(now time.Time) int64 {
			if now.Before(netflixAt("13:41:08.000")) {
				return netflixPosition(now, "13:36:12.000", 1027644) // the episode before
			}
			return netflixPosition(now, "13:41:10.000", 2251)
		}, []string{
			"13:41:09.5 ad=true",  // first line of the new decoder at 13:41:09.168
			"13:41:40.0 ad=false", // dip from 13:41:38.692 to 13:41:39.640
		}},
		{"netflix-20261128-1347", "13:47:29.000", "13:59:44.000", func(now time.Time) int64 {
			return netflixPosition(now, "13:47:30.000", 371860)
		}, []string{
			"13:58:18.0 ad=true",  // dip from 13:58:17.019 to 13:58:17.853
			"13:59:34.0 ad=false", // dip from 13:59:33.011 to 13:59:33.928
		}},
		{"netflix-20261128-1510", "15:10:13.500", "15:10:53.000", func(now time.Time) int64 {
			return netflixPosition(now, "15:10:15.000", 364)
		}, []string{
			"15:10:14.5 ad=true",  // first line of the new decoder at 15:10:14.260
			"15:10:45.0 ad=false", // dip from 15:10:43.897 to 15:10:44.811
		}},
		// The playback resumes at 39 seconds, so no ad comes first.
		{"netflix-20261128-1511", "15:11:38.000", "15:11:47.000", func(now time.Time) int64 {
			return netflixPosition(now, "15:11:40.000", 39020)
		}, nil},
	} {
		var got []string
		ad := false
		for now := netflixAt(c.from); !now.After(netflixAt(c.to)); now = now.Add(500 * time.Millisecond) {
			if v := netflixAdPlaying(netflixOutput(lines, re, now, c.position(now))); v != ad {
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
		// A playback start. The uptime is 500 seconds at the time now.
		{"start at the beginning of the episode", "now=1000\nup=500.00\n" + netflixPlaybackLine(5000, 500000) + start(995, "233"), true},
		{"start in the middle of the episode", "now=1000\nup=500.00\n" + netflixPlaybackLine(45000, 500000) + start(995, "233"), false},
		{"old position moved on to the time now", "now=1000\nup=500.00\n" + netflixPlaybackLine(1000, 496000) + start(995, "233"), true},
		{"ad break before the episode past the limit", "now=1000\nup=500.00\n" + netflixPlaybackLine(100000, 500000) + start(900, "233"), false},
		{"dip after the start at the beginning", "now=1000\nup=500.00\n" + netflixPlaybackLine(50000, 500000) + start(950, "233") + dip(990, "233"), false},
		{"start with no uptime", "now=1000\n" + netflixPlaybackLine(5000, 500000) + start(995, "233"), false},
		{"start with no playback line", "now=1000\nup=500.00\n" + start(995, "233"), false},
	} {
		if got := netflixAdPlaying(c.out); got != c.ad {
			t.Errorf("%s: ad=%v, want %v", c.name, got, c.ad)
		}
	}
}

func TestNetflixCommand(t *testing.T) {
	window := fmt.Sprintf("$((n-%d))", int(2*netflixMaxBreak.Seconds()))
	for _, part := range []string{"package=" + netflixPackage, `case "$s" in *state=PLAYING*) ;; *) exit 0 ;; esac`, "/proc/uptime", window} {
		if !strings.Contains(netflixCommand, part) {
			t.Errorf("netflixCommand has no %q: %s", part, netflixCommand)
		}
	}
	if d := newDetector(netflixPackage); d.command != netflixCommand || d.onScreen != nil {
		t.Errorf("Netflix does not use the log command: %q", d.command)
	}
}
