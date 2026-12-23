//go:build race

package acctbroker

const (
	raceDetector = true
	raceSlowdown = 10
)
