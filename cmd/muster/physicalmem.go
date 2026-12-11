package main

// osPhysicalMemoryBytes is implemented per platform: /proc on Linux, sysctl on
// macOS, and nothing elsewhere. It returns false when the figure cannot be read,
// and the caller then leaves the memory bound off rather than guessing a size
// (muster #541).
