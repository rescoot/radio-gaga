package client

import (
	"crypto/tls"
	"strconv"
	"time"
)

// buildEpoch is set at link time to the Unix time of the build source:
// SOURCE_DATE_EPOCH, or the commit time of HEAD.
var buildEpoch string

var buildTime = parseBuildEpoch(buildEpoch)

func parseBuildEpoch(s string) time.Time {
	seconds, err := strconv.ParseInt(s, 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0)
}

// withBuildTimeFloor never lets certificate verification run at a time before
// the binary was built. Stock MDBs have no RTC and boot with a clock in the
// past; while NTP is unreachable, certificates issued before the build still
// verify. Go checks the chain, hostname and validity period against
// Config.Time, so nothing else is relaxed and expiry is checked against the
// later of the two times.
func withBuildTimeFloor(base *tls.Config) *tls.Config {
	if buildTime.IsZero() {
		return base
	}
	cfg := base.Clone()
	now := cfg.Time
	if now == nil {
		now = time.Now
	}
	cfg.Time = func() time.Time {
		t := now()
		if t.Before(buildTime) {
			return buildTime
		}
		return t
	}
	return cfg
}
