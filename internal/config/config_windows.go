package config

// On Windows every fsnotify watch costs an open directory handle and two
// buffers of at least 4 KB, one here and one in the kernel.
const defaultMaxWatches = 4096
