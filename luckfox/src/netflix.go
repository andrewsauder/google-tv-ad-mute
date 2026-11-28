package main

// Netflix detection.
//
// Netflix gives no direct ad marker. Four captures with Capture-AdTest.ps1
// show this:
//
//   - The media session stays at PLAYING, speed 1.0, during an ad. Its
//     position counts the ads and the show as one timeline.
//   - Netflix draws its whole interface on one view, so the screen elements
//     do not change.
//   - Netflix blocks screen captures of its window. The box logs "FB is
//     protected: PERMISSION_DENIED", and screencap gives no image. So no
//     screen check is possible.
//   - The app writes no ad lines to the log. The audio format and the audio
//     bitrate do not change at a mid-episode ad break.
//
// The marker comes from the video decoder of the box. At each switch between
// the show and an ad break, the video drops to a low size for about 1
// second, and then comes back:
//
//	VDA: [0##233]"[NeedResolutionChange] dpb(16->16),size(1920x1080->480x270)"
//	VDA: [0##233]"[NeedResolutionChange] dpb(16->16),size(480x270->1920x1080)"
//
// Here, such a short drop is a dip. The captures hold four dips. The two
// lines of each dip were 0.83 to 0.95 seconds apart, and the low size was
// 480x270 each time. During about 16 minutes of show, the size did not
// change. A change of stream quality to match the network speed lasts one
// stream segment or more, which is a few seconds, so it is not a dip. This
// is not confirmed on the box.
//
// A dip marks both the start and the end of a break, so the detector counts
// the dips. These rules keep a missed dip or an extra dip from muting the
// show for long:
//
//   - A break lasts at most netflixMaxBreak. After that, the detector reports
//     no ad, even with no dip.
//   - A dip less than netflixMaxBreak after the dip before it never starts a
//     break. Breaks are minutes apart, so such a dip ends a break.
//   - A dip less than netflixMaxBreak after the start of a playback ends an
//     ad break before the episode.
//
// An ad break before the episode starts with the playback, so no dip marks
// its start. The media session position tells it apart. Three playbacks in
// the captures started at the beginning of an episode, at a position under
// 1 second. All three started with an ad, which lasted 30 seconds, and a dip
// ended it. One playback resumed an episode at 39 seconds, and no ad came
// first. So the detector reports an ad from the start of a playback at the
// beginning of an episode until the first dip, for at most
// netflixMaxPreRoll. If such a playback has no ad first, ad-mute mutes the
// start of the show. The captures hold no case of this.
//
// The position in the media session is the position at its "updated" time,
// on the clock of /proc/uptime. The detector moves the position on to the
// current time, and then back to the start of the playback.
//
// The VDA lines come from the Amlogic video decoder service of the Onn box.
// Each line holds the ID of the decoder, such as 233. A new playback gets a
// new decoder. Its first line has the old size 0x0, such as
// size(0x0->1920x1080).

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const netflixPackage = "com.netflix.ninja"

const (
	// netflixMaxBreak is the longest ad break. The break in the capture
	// lasted 76 seconds.
	netflixMaxBreak = 3 * time.Minute

	// netflixDipMax is the longest dip. The dips in the captures lasted 0.83
	// to 0.95 seconds.
	netflixDipMax = 2 * time.Second

	// netflixMaxPreRoll is the longest ad break before an episode. The
	// three in the captures lasted 30 seconds.
	netflixMaxPreRoll = 90 * time.Second

	// netflixStartSlack is the largest start position, in the episode, of a
	// playback at the beginning of an episode. The resumed playback in the
	// captures started at 39 seconds.
	netflixStartSlack = 10 * time.Second
)

// netflixCommand prints nothing unless Netflix plays. While Netflix plays, it
// prints these lines:
//
//   - the device time as "now=<epoch seconds>"
//   - the uptime of the box as "up=<seconds>"
//   - the PlaybackState line of the Netflix media session
//   - the video size changes of the last 6 minutes (2 x netflixMaxBreak),
//     each led by its epoch time
//
// Six minutes cover the dips of the current break and the dip or the
// playback start before it.
//
// The --pid option makes logcat read only the lines of the video decoder
// service. If pidof does not find the service, logcat reads all the lines.
// That is slower, but the output is the same.
const netflixCommand = "s=$(dumpsys media_session | grep -A20 'package=" + netflixPackage + "' | grep -m1 'state=PlaybackState'); " +
	"case \"$s\" in *state=PLAYING*) ;; *) exit 0 ;; esac; " +
	"n=$(date +%s); read u x </proc/uptime; echo now=$n; echo up=$u; echo \"$s\"; " +
	"p=$(pidof -s android.hardware.media.c2@1.2-service) && f=--pid=$p; " +
	"logcat -d -v epoch -t $((n-360)).000 $f -e 'NeedResolutionChange' -s VDA"

// netflixSizeChange matches a size change line of the video decoder. It
// finds the decoder ID, the old size and the new size.
var netflixSizeChange = regexp.MustCompile(`##(\d+)\].*NeedResolutionChange.*size\((\d+)x(\d+)->(\d+)x(\d+)\)`)

// netflixPlayback matches the PlaybackState line of the media session. It
// finds the position in milliseconds, the speed, and the "updated" time in
// milliseconds of uptime.
var netflixPlayback = regexp.MustCompile(`\{state=PLAYING\(\d+\), position=(\d+),.* speed=([\d.]+), updated=(\d+)`)

// netflixAdPlaying reads the output of netflixCommand. It finds the dips of
// the newest decoder, and applies the rules at the top of this file.
func netflixAdPlaying(out string) bool {
	type change struct {
		t        float64
		id       string
		from, to int // pixel counts of the old size and the new size
	}
	now, up := -1.0, -1.0
	pos := math.NaN() // the current position in the episode, in seconds
	var playback []string
	var changes []change
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "now="); ok {
			if t, err := strconv.ParseFloat(v, 64); err == nil {
				now = t
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "up="); ok {
			if t, err := strconv.ParseFloat(v, 64); err == nil {
				up = t
			}
			continue
		}
		if m := netflixPlayback.FindStringSubmatch(line); m != nil {
			playback = m
			continue
		}
		m := netflixSizeChange.FindStringSubmatch(line)
		if m == nil {
			continue // a header such as "--------- beginning of main"
		}
		t, err := strconv.ParseFloat(strings.Fields(line)[0], 64)
		if err != nil {
			continue
		}
		n := func(i int) int { v, _ := strconv.Atoi(m[i]); return v }
		changes = append(changes, change{t, m[1], n(2) * n(3), n(4) * n(5)})
	}
	if now <= 0 || len(changes) == 0 {
		return false
	}
	if playback != nil && up > 0 {
		p, _ := strconv.ParseFloat(playback[1], 64)
		speed, _ := strconv.ParseFloat(playback[2], 64)
		updated, _ := strconv.ParseFloat(playback[3], 64)
		pos = p/1000 + speed*(up-updated/1000)
	}

	// Only the decoder of the newest line counts. The lines of an older
	// decoder come from an earlier playback.
	id := changes[len(changes)-1].id
	maxBreak := netflixMaxBreak.Seconds()
	start, lastDip, adStart := math.Inf(-1), math.Inf(-1), 0.0
	inAd := false
	var prev *change
	for i := range changes {
		c := &changes[i]
		if c.id != id {
			continue
		}
		if c.from == 0 {
			start = c.t // the first line of the decoder
		}
		dip := prev != nil && prev.to < prev.from && c.from == prev.to &&
			c.to > c.from && c.t-prev.t <= netflixDipMax.Seconds()
		prev = c
		if !dip {
			continue
		}
		if inAd && c.t-adStart > maxBreak {
			inAd = false // the break passed the limit
		}
		switch {
		case inAd:
			inAd = false // the dip ends the break
		case c.t-lastDip <= maxBreak:
			// A break never starts this soon after a dip, so the dip ends a
			// break that ad-mute did not mute.
		case c.t-start <= maxBreak:
			// The dip ends an ad break before the episode.
		default:
			inAd, adStart = true, c.t
		}
		lastDip = c.t
	}
	if inAd {
		return now-adStart <= maxBreak
	}

	// An ad break before the episode: the playback started at the beginning
	// of the episode, and no dip came yet. A comparison with NaN is false,
	// so an unknown position gives no ad.
	sinceStart := now - start
	return math.IsInf(lastDip, -1) && sinceStart <= netflixMaxPreRoll.Seconds() &&
		pos-sinceStart < netflixStartSlack.Seconds()
}
