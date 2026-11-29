package ratelimit

import (
	"testing"
	"time"
)

func TestHumanDurationRoundsUp(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "30 秒", 29500 * time.Millisecond: "30 秒", 60 * time.Second: "1 分钟", 61 * time.Second: "2 分钟",
		time.Hour: "1 小时", time.Hour + time.Second: "2 小时", 24 * time.Hour: "1 天", 25 * time.Hour: "2 天", 0: "1 秒",
		59*time.Minute + 30*time.Second: "60 分钟",
	} {
		if got := humanDuration(d); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestFormatWindow(t *testing.T) {
	for d, want := range map[time.Duration]string{24 * time.Hour: "1d", time.Hour: "1h", 90 * time.Second: "90s", 15 * time.Minute: "15m"} {
		if got := FormatWindow(d); got != want {
			t.Errorf("FormatWindow(%v) = %q, want %q", d, got, want)
		}
	}
	if got := humanWindow(90 * time.Second); got != "90 秒" {
		t.Error(got)
	}
}
