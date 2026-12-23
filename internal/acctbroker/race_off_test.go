//go:build !race

package acctbroker

const (
	raceDetector = false
	raceSlowdown = 1
)
