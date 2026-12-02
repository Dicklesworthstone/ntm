package quota

// Claude quota meters are read only from the current usage panel by
// ReadVisibleQuota and claudeOverlayQuota in passive.go. Generic transcript
// parsing must not turn historical percentages or retry prose into a reading.
