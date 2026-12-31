package config

// On Windows every fsnotify watch costs an open directory handle and two
// buffers of 8 KB, one here and one in the kernel.
const defaultMaxWatches = 4096
