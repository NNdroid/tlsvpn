//go:build !linux

package main

func readSystemClockCalibration() clockCalibration {
	return clockCalibration{State: clockStateUnsupportedOS}
}
