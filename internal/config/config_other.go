//go:build !windows

package config

// The kernel has its own limit, fs.inotify.max_user_watches on Linux.
const defaultMaxWatches = 1 << 20
