package config

import "syscall"

func statChangeTime(sys *syscall.Stat_t) int64 { return sys.Ctim.Nano() }
