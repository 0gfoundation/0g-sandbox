//go:build race

package acctbroker

const (
	raceDetector = true
	raceSlowdown = 10
	busyMachine  = 4
)
