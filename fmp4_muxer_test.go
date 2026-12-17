package gokhttp_download

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	mp4 "github.com/BRUHItsABunny/gomedia/go-mp4"
	mpeg2 "github.com/BRUHItsABunny/gomedia/go-mpeg2"
)

// segmentFile tracks a media segment with its segment number for ordering.
type segmentFile struct {
	segNum int
	path   string
}

// loadTestSegments reads testdata/ and returns deduplicated, sorted segment lists.
func loadTestSegments(t *testing.T) (videoInit string, audioInit string, videoSegs []segmentFile, audioSegs []segmentFile) {
	t.Helper()
	dir := "testdata"

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Skipf("the recorded segments are not here, they are too large for the repo: %v", err)
	}

	videoRe := regexp.MustCompile(`^\d+_video_seg_\d+_(\d+)_`)
	audioRe := regexp.MustCompile(`^\d+_audio_seg_\d+_(\d+)_`)
	seenVideo := map[int]bool{}
	seenAudio := map[int]bool{}

	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)

		if name == "000001_init_video.mp4" {
			videoInit = path
			continue
		}
		if name == "000002_init_audio.mp4" {
			audioInit = path
			continue
		}

		if m := videoRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !seenVideo[n] {
				seenVideo[n] = true
				videoSegs = append(videoSegs, segmentFile{segNum: n, path: path})
			}
		}
		if m := audioRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !seenAudio[n] {
				seenAudio[n] = true
				audioSegs = append(audioSegs, segmentFile{segNum: n, path: path})
			}
		}
	}

	sort.Slice(videoSegs, func(i, j int) bool { return videoSegs[i].segNum < videoSegs[j].segNum })
	sort.Slice(audioSegs, func(i, j int) bool { return audioSegs[i].segNum < audioSegs[j].segNum })

	if videoInit == "" || audioInit == "" {
		t.Fatal("missing init segments in testdata/")
	}
	if len(videoSegs) == 0 || len(audioSegs) == 0 {
		t.Fatal("no media segments found in testdata/")
	}
	return
}

// tsPacketInfo holds one frame's timing info extracted from ffprobe.
type tsPacketInfo struct {
	codecType string
	pts       float64
	dts       float64
}

// ffprobePackets runs ffprobe on a TS file and extracts per-packet timestamps.
func ffprobePackets(t *testing.T, tsPath string) []tsPacketInfo {
	t.Helper()
	cmd := exec.Command("ffprobe",
		"-v", "quiet",
		"-show_packets",
		"-show_entries", "packet=codec_type,pts_time,dts_time",
		"-of", "csv=p=0",
		tsPath,
	)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffprobe failed on %s: %v", tsPath, err)
	}

	var packets []tsPacketInfo
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 {
			continue
		}
		codecType := strings.TrimSpace(fields[0])
		ptsStr := strings.TrimSpace(fields[1])
		dtsStr := strings.TrimSpace(fields[2])
		if ptsStr == "N/A" || dtsStr == "N/A" {
			continue
		}
		if codecType != "video" && codecType != "audio" {
			continue
		}
		pts, err1 := strconv.ParseFloat(ptsStr, 64)
		dts, err2 := strconv.ParseFloat(dtsStr, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		packets = append(packets, tsPacketInfo{codecType: codecType, pts: pts, dts: dts})
	}
	return packets
}

// TestFMP4DemuxerToTS processes testdata segments through FMP4Demuxer and
// compares the output timestamps against ffmpeg's direct concatenation.
func TestFMP4DemuxerToTS(t *testing.T) {
	videoInit, audioInit, videoSegs, audioSegs := loadTestSegments(t)

	videoInitData, err := os.ReadFile(videoInit)
	if err != nil {
		t.Fatal(err)
	}
	audioInitData, err := os.ReadFile(audioInit)
	if err != nil {
		t.Fatal(err)
	}

	// Create Go TS output via FMP4Demuxer
	goTSPath := filepath.Join(t.TempDir(), "go_output.ts")
	goFile, err := os.Create(goTSPath)
	if err != nil {
		t.Fatal(err)
	}

	muxer := NewStreamMuxer(goFile)
	demux := NewFMP4Demuxer(muxer)
	demux.SetInitSegment(videoInitData)
	demux.SetAudioInitSegment(audioInitData)

	// Process segments in the order they would have arrived (sorted by sequence prefix).
	// Combine all segments and sort by their original download order (prefix number).
	type orderedSeg struct {
		prefix  int
		isAudio bool
		path    string
	}
	var allSegs []orderedSeg

	prefixRe := regexp.MustCompile(`^(\d+)_`)
	for _, s := range videoSegs {
		name := filepath.Base(s.path)
		if m := prefixRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			allSegs = append(allSegs, orderedSeg{prefix: n, isAudio: false, path: s.path})
		}
	}
	for _, s := range audioSegs {
		name := filepath.Base(s.path)
		if m := prefixRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			allSegs = append(allSegs, orderedSeg{prefix: n, isAudio: true, path: s.path})
		}
	}
	sort.Slice(allSegs, func(i, j int) bool { return allSegs[i].prefix < allSegs[j].prefix })

	for _, seg := range allSegs {
		data, err := os.ReadFile(seg.path)
		if err != nil {
			t.Fatalf("reading %s: %v", seg.path, err)
		}
		if seg.isAudio {
			if err := demux.ProcessAudioSegment(data); err != nil {
				t.Fatalf("ProcessAudioSegment(%s): %v", seg.path, err)
			}
		} else {
			if err := demux.ProcessSegment(data); err != nil {
				t.Fatalf("ProcessSegment(%s): %v", seg.path, err)
			}
		}
	}
	if err := demux.FlushAll(); err != nil {
		t.Fatalf("FlushAll: %v", err)
	}
	goFile.Close()

	// Create ffmpeg reference TS via direct fMP4 concatenation
	ffmpegTSPath := filepath.Join(t.TempDir(), "ffmpeg_output.ts")
	concatVideoPath := filepath.Join(t.TempDir(), "concat_video.mp4")
	concatAudioPath := filepath.Join(t.TempDir(), "concat_audio.mp4")

	// Build concatenated video fMP4
	concatVideo, err := os.Create(concatVideoPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := concatVideo.Write(videoInitData); err != nil {
		t.Fatal(err)
	}
	for _, seg := range videoSegs {
		data, _ := os.ReadFile(seg.path)
		if _, err := concatVideo.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	concatVideo.Close()

	// Build concatenated audio fMP4
	concatAudio, err := os.Create(concatAudioPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := concatAudio.Write(audioInitData); err != nil {
		t.Fatal(err)
	}
	for _, seg := range audioSegs {
		data, _ := os.ReadFile(seg.path)
		if _, err := concatAudio.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	concatAudio.Close()

	// Run ffmpeg to mux into TS
	cmd := exec.Command("ffmpeg", "-y",
		"-i", concatVideoPath,
		"-i", concatAudioPath,
		"-c", "copy",
		"-f", "mpegts",
		ffmpegTSPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg failed: %v\n%s", err, out)
	}

	// Compare packet timestamps
	goPackets := ffprobePackets(t, goTSPath)
	ffmpegPackets := ffprobePackets(t, ffmpegTSPath)

	t.Logf("Go output: %d packets, ffmpeg reference: %d packets", len(goPackets), len(ffmpegPackets))

	// Split by stream type for comparison
	goVideo := filterPackets(goPackets, "video")
	goAudio := filterPackets(goPackets, "audio")
	ffVideo := filterPackets(ffmpegPackets, "video")
	ffAudio := filterPackets(ffmpegPackets, "audio")

	t.Logf("Go: %d video + %d audio frames", len(goVideo), len(goAudio))
	t.Logf("ffmpeg: %d video + %d audio frames", len(ffVideo), len(ffAudio))

	// Frame counts should match
	if len(goVideo) != len(ffVideo) {
		t.Errorf("video frame count mismatch: go=%d ffmpeg=%d", len(goVideo), len(ffVideo))
	}
	if len(goAudio) != len(ffAudio) {
		t.Errorf("audio frame count mismatch: go=%d ffmpeg=%d", len(goAudio), len(ffAudio))
	}

	// Compare timestamps. The absolute start times may differ (TS muxer adds
	// implementation-specific initial delay), so we compare relative to the
	// first frame of each stream.
	const toleranceMs = 2.0 // allow 2ms tolerance for rounding

	compareTimestamps(t, "video", goVideo, ffVideo, toleranceMs)
	compareTimestamps(t, "audio", goAudio, ffAudio, toleranceMs)
}

func filterPackets(packets []tsPacketInfo, codecType string) []tsPacketInfo {
	var out []tsPacketInfo
	for _, p := range packets {
		if p.codecType == codecType {
			out = append(out, p)
		}
	}
	return out
}

func compareTimestamps(t *testing.T, name string, goPackets, ffPackets []tsPacketInfo, toleranceMs float64) {
	t.Helper()
	n := len(goPackets)
	if len(ffPackets) < n {
		n = len(ffPackets)
	}
	if n == 0 {
		t.Errorf("%s: no packets to compare", name)
		return
	}

	// Normalize: subtract first DTS from each stream
	goBase := goPackets[0].dts
	ffBase := ffPackets[0].dts

	tolerance := toleranceMs / 1000.0 // convert to seconds
	maxDtsDiff := 0.0
	maxPtsDiff := 0.0
	failures := 0

	for i := 0; i < n; i++ {
		goDts := goPackets[i].dts - goBase
		ffDts := ffPackets[i].dts - ffBase
		goPts := goPackets[i].pts - goBase
		ffPts := ffPackets[i].pts - ffBase

		dtsDiff := math.Abs(goDts - ffDts)
		ptsDiff := math.Abs(goPts - ffPts)

		if dtsDiff > maxDtsDiff {
			maxDtsDiff = dtsDiff
		}
		if ptsDiff > maxPtsDiff {
			maxPtsDiff = ptsDiff
		}

		if dtsDiff > tolerance || ptsDiff > tolerance {
			if failures < 10 {
				t.Errorf("%s frame %d: go dts=%.6f pts=%.6f, ffmpeg dts=%.6f pts=%.6f (dts_diff=%.3fms pts_diff=%.3fms)",
					name, i, goDts, goPts, ffDts, ffPts, dtsDiff*1000, ptsDiff*1000)
			}
			failures++
		}
	}

	if failures > 10 {
		t.Errorf("%s: %d more timestamp mismatches suppressed", name, failures-10)
	}

	t.Logf("%s: compared %d frames, max dts diff=%.3fms, max pts diff=%.3fms",
		name, n, maxDtsDiff*1000, maxPtsDiff*1000)
}

// TestMergeM4SToMP4 tests the gomedia MergeM4S function by comparing its
// output timestamps against ffmpeg's direct concatenation.
func TestMergeM4SToMP4(t *testing.T) {
	videoInit, audioInit, videoSegs, audioSegs := loadTestSegments(t)

	videoInitData, _ := os.ReadFile(videoInit)
	audioInitData, _ := os.ReadFile(audioInit)

	// Use MergeM4S to create an MP4
	goMP4Path := filepath.Join(t.TempDir(), "merged.mp4")
	goFile, err := os.Create(goMP4Path)
	if err != nil {
		t.Fatal(err)
	}

	videoSegReaders := make([]io.ReadSeeker, len(videoSegs))
	for i, seg := range videoSegs {
		data, _ := os.ReadFile(seg.path)
		videoSegReaders[i] = bytes.NewReader(data)
	}
	audioSegReaders := make([]io.ReadSeeker, len(audioSegs))
	for i, seg := range audioSegs {
		data, _ := os.ReadFile(seg.path)
		audioSegReaders[i] = bytes.NewReader(data)
	}

	err = mp4.MergeM4S(goFile, []mp4.M4SStream{
		{Init: bytes.NewReader(videoInitData), Segments: videoSegReaders},
		{Init: bytes.NewReader(audioInitData), Segments: audioSegReaders},
	})
	if err != nil {
		t.Fatalf("MergeM4S: %v", err)
	}
	goFile.Close()

	// Convert to TS for comparison
	goTSPath := filepath.Join(t.TempDir(), "merged.ts")
	cmd := exec.Command("ffmpeg", "-y", "-i", goMP4Path, "-c", "copy", "-f", "mpegts", goTSPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg convert failed: %v\n%s", err, out)
	}

	// Create ffmpeg reference
	ffmpegTSPath := filepath.Join(t.TempDir(), "ffmpeg_ref.ts")
	concatVideoPath := filepath.Join(t.TempDir(), "concat_video.mp4")
	concatAudioPath := filepath.Join(t.TempDir(), "concat_audio.mp4")

	concatVideo, _ := os.Create(concatVideoPath)
	if _, err := concatVideo.Write(videoInitData); err != nil {
		t.Fatal(err)
	}
	for _, seg := range videoSegs {
		data, _ := os.ReadFile(seg.path)
		if _, err := concatVideo.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	concatVideo.Close()

	concatAudio, _ := os.Create(concatAudioPath)
	if _, err := concatAudio.Write(audioInitData); err != nil {
		t.Fatal(err)
	}
	for _, seg := range audioSegs {
		data, _ := os.ReadFile(seg.path)
		if _, err := concatAudio.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	concatAudio.Close()

	cmd = exec.Command("ffmpeg", "-y",
		"-i", concatVideoPath, "-i", concatAudioPath,
		"-c", "copy", "-f", "mpegts", ffmpegTSPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg ref failed: %v\n%s", err, out)
	}

	// Compare
	goPackets := ffprobePackets(t, goTSPath)
	ffPackets := ffprobePackets(t, ffmpegTSPath)

	goVideo := filterPackets(goPackets, "video")
	goAudio := filterPackets(goPackets, "audio")
	ffVideo := filterPackets(ffPackets, "video")
	ffAudio := filterPackets(ffPackets, "audio")

	t.Logf("MergeM4S: %d video + %d audio, ffmpeg: %d video + %d audio",
		len(goVideo), len(goAudio), len(ffVideo), len(ffAudio))

	// Allow 1-frame tolerance: container conversions may differ in trailing frame handling
	if abs(len(goVideo)-len(ffVideo)) > 1 {
		t.Errorf("video frame count: go=%d ffmpeg=%d", len(goVideo), len(ffVideo))
	}
	if abs(len(goAudio)-len(ffAudio)) > 1 {
		t.Errorf("audio frame count: go=%d ffmpeg=%d", len(goAudio), len(ffAudio))
	}

	const toleranceMs = 2.0
	compareTimestamps(t, "video", goVideo, ffVideo, toleranceMs)
	compareTimestamps(t, "audio", goAudio, ffAudio, toleranceMs)
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// TestFMP4DemuxerPlayable verifies the Go output is playable by checking
// ffprobe can read it without errors and reports reasonable duration.
func TestFMP4DemuxerPlayable(t *testing.T) {
	videoInit, audioInit, videoSegs, audioSegs := loadTestSegments(t)

	videoInitData, _ := os.ReadFile(videoInit)
	audioInitData, _ := os.ReadFile(audioInit)

	goTSPath := filepath.Join(t.TempDir(), "playable.ts")
	goFile, err := os.Create(goTSPath)
	if err != nil {
		t.Fatal(err)
	}

	muxer := NewStreamMuxer(goFile)
	demux := NewFMP4Demuxer(muxer)
	demux.SetInitSegment(videoInitData)
	demux.SetAudioInitSegment(audioInitData)

	// Process all segments in download order
	type orderedSeg struct {
		prefix  int
		isAudio bool
		path    string
	}
	var allSegs []orderedSeg
	prefixRe := regexp.MustCompile(`^(\d+)_`)
	for _, s := range videoSegs {
		name := filepath.Base(s.path)
		if m := prefixRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			allSegs = append(allSegs, orderedSeg{prefix: n, isAudio: false, path: s.path})
		}
	}
	for _, s := range audioSegs {
		name := filepath.Base(s.path)
		if m := prefixRe.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			allSegs = append(allSegs, orderedSeg{prefix: n, isAudio: true, path: s.path})
		}
	}
	sort.Slice(allSegs, func(i, j int) bool { return allSegs[i].prefix < allSegs[j].prefix })

	for _, seg := range allSegs {
		data, _ := os.ReadFile(seg.path)
		if seg.isAudio {
			if err := demux.ProcessAudioSegment(data); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := demux.ProcessSegment(data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := demux.FlushAll(); err != nil {
		t.Fatal(err)
	}
	goFile.Close()

	// Check playability with ffprobe
	cmd := exec.Command("ffprobe",
		"-v", "error",
		"-show_entries", "stream=codec_type,duration,start_time",
		"-of", "csv=p=0",
		goTSPath,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe error: %v\n%s", err, out)
	}
	t.Logf("ffprobe output:\n%s", out)

	// Verify both streams are present
	outStr := string(out)
	if !strings.Contains(outStr, "video") {
		t.Error("no video stream detected in output")
	}
	if !strings.Contains(outStr, "audio") {
		t.Error("no audio stream detected in output")
	}

	// Check duration is reasonable (should be ~52-55 seconds based on test data)
	packets := ffprobePackets(t, goTSPath)
	if len(packets) == 0 {
		t.Fatal("no packets in output")
	}
	lastPkt := packets[len(packets)-1]
	firstPkt := packets[0]
	duration := lastPkt.dts - firstPkt.dts
	t.Logf("output duration: %.1fs", duration)
	if duration < 40 || duration > 70 {
		t.Errorf("unexpected duration %.1fs (expected ~52s)", duration)
	}

	// Check audio-video sync: both streams should start within 2 seconds of each other
	var firstVideo, firstAudio float64
	foundVideo, foundAudio := false, false
	for _, p := range packets {
		if !foundVideo && p.codecType == "video" {
			firstVideo = p.dts
			foundVideo = true
		}
		if !foundAudio && p.codecType == "audio" {
			firstAudio = p.dts
			foundAudio = true
		}
		if foundVideo && foundAudio {
			break
		}
	}
	if foundVideo && foundAudio {
		syncDiff := math.Abs(firstVideo - firstAudio)
		t.Logf("audio-video start offset: %.3fs", syncDiff)
		if syncDiff > 2.0 {
			t.Errorf("audio-video sync too far apart: %.3fs", syncDiff)
		}
	}
}

// Ensure mpeg2 import is used (for type reference in StreamMuxer).
var _ mpeg2.TS_STREAM_TYPE

func init() {
	// Ensure we reference fmt to avoid unused import
	_ = fmt.Sprint
}

// Sound that begins before the first picture can't be shown with anything. It must not come
// at the end of the recording either.
func TestFMP4SoundBeforePicture(t *testing.T) {
	d := &FMP4Demuxer{}
	if !d.place(true, 5000) || d.place(false, 4980) || !d.place(false, 5000) || !d.place(true, 5040) {
		t.Error("only the sound before the first picture has to go")
	}
	// A stream that starts its times over isn't early.
	if !d.place(false, 5_000_000) || d.origin != 5000 {
		t.Error("a later sound was left out")
	}
	d.origin = 5_000_000
	if !d.place(false, 100) {
		t.Error("the sound after a restart was left out")
	}
}
