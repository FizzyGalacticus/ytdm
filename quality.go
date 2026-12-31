package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// mediaInfo is what ffprobe says about a video file.
type mediaInfo struct {
	seconds int
	tags    map[string]string // names in lowercase
	quality mediaQuality
}

// mediaQuality is what copies of one video are compared by.
type mediaQuality struct {
	width, height int
	fps           float64
	bitrate       float64 // video only, bits per second; 0 when unknown
	codec         string
}

func (q mediaQuality) known() bool { return q.width > 0 && q.height > 0 }

func (q mediaQuality) String() string {
	if !q.known() {
		return ""
	}
	text := fmt.Sprintf("%dp %s", min(q.width, q.height), strings.ToUpper(q.codec))
	if q.bitrate > 0 {
		text += fmt.Sprintf(", %.1f Mbps", q.bitrate/1e6)
	}
	return text
}

// codecEfficiency is roughly how much more picture a codec gets out of the same bitrate
// than H.264.
var codecEfficiency = map[string]float64{"hevc": 1.5, "vp9": 1.5, "av1": 1.9, "mpeg4": 0.6, "mpeg2video": 0.5}

// compareQuality returns 1 when a is better, -1 when b is, and 0 when there's no real
// difference: resolution counts first, then frame rate, then bitrate.
func compareQuality(a, b mediaQuality) int {
	effective := func(q mediaQuality) float64 {
		if factor, ok := codecEfficiency[q.codec]; ok {
			return q.bitrate * factor
		}
		return q.bitrate
	}
	pairs := [][2]float64{
		{float64(a.width * a.height), float64(b.width * b.height)},
		{a.fps, b.fps},
		{effective(a), effective(b)},
	}
	for _, p := range pairs {
		// Small differences come from cropping, rounding, and remuxing.
		if p[0] > 0 && p[1] > 0 {
			switch {
			case p[0] > p[1]*1.1:
				return 1
			case p[1] > p[0]*1.1:
				return -1
			}
		}
	}
	return 0
}

// probeMedia reads a video file's length, tags, and quality. They're empty if it can't be read.
func probeMedia(path string) mediaInfo {
	out, err := exec.Command(ffprobePath, "-v", "quiet", "-print_format", "json", "-show_format", "-show_streams", path).Output()
	if err != nil {
		return mediaInfo{}
	}
	var probe struct {
		Format struct {
			Duration string            `json:"duration"`
			BitRate  string            `json:"bit_rate"`
			Tags     map[string]string `json:"tags"`
		} `json:"format"`
		Streams []struct {
			CodecType   string `json:"codec_type"`
			CodecName   string `json:"codec_name"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			FrameRate   string `json:"avg_frame_rate"`
			BitRate     string `json:"bit_rate"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &probe) != nil {
		return mediaInfo{}
	}
	number := func(s string) float64 {
		n, _ := strconv.ParseFloat(s, 64)
		return n
	}
	info := mediaInfo{seconds: int(number(probe.Format.Duration)), tags: map[string]string{}}
	for key, value := range probe.Format.Tags {
		info.tags[strings.ToLower(key)] = value
	}
	audio := 0.0
	for _, s := range probe.Streams {
		switch {
		case s.CodecType == "audio":
			audio += number(s.BitRate)
		case s.CodecType == "video" && s.Disposition.AttachedPic == 0 && !info.quality.known():
			info.quality = mediaQuality{width: s.Width, height: s.Height, bitrate: number(s.BitRate), codec: s.CodecName}
			if num, den, ok := strings.Cut(s.FrameRate, "/"); ok && number(den) > 0 {
				info.quality.fps = number(num) / number(den)
			}
		}
	}
	// Matroska and WebM only give the total.
	if info.quality.known() && info.quality.bitrate == 0 {
		info.quality.bitrate = max(number(probe.Format.BitRate)-audio, 0)
	}
	return info
}

var qualityTexts sync.Map

// qualityText describes a file's quality for the UI, reading each version of a file once.
func qualityText(path string) string {
	stat, err := os.Stat(path)
	if err != nil {
		return ""
	}
	key := fmt.Sprintf("%s|%d|%d", path, stat.Size(), stat.ModTime().UnixNano())
	if text, ok := qualityTexts.Load(key); ok {
		return text.(string)
	}
	text := probeMedia(path).quality.String()
	qualityTexts.Store(key, text)
	return text
}
