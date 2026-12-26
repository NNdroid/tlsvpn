//go:build linux

package main

import "syscall"

// Linux adjtimex STA_UNSYNC bit (include/uapi/linux/timex.h).
const linuxStaUnsync = 0x0040

func readSystemClockCalibration() clockCalibration {
	var tx syscall.Timex
	if _, err := syscall.Adjtimex(&tx); err != nil {
		return clockCalibration{State: clockStateUnsupportedOS}
	}
	if tx.Status&linuxStaUnsync != 0 {
		return clockCalibration{State: clockStateUnsynced}
	}
	if tx.Maxerror < 0 {
		return clockCalibration{State: clockStateUnsynced}
	}
	var est uint64
	if tx.Esterror > 0 {
		est = uint64(tx.Esterror)
	}
	return clockCalibration{
		Synced:     true,
		MaxErrorUS: uint64(tx.Maxerror),
		EstErrorUS: est,
		State:      clockStateCalibrated,
		Source:     "adjtimex",
	}
}
