package httpapi

// ActiveStreams reports the SSE handlers currently running.
func ActiveStreams() int64 { return activeStreams.Load() }

// SSEBuffer is how many frames a stream queues for its writer.
const SSEBuffer = sseBuffer
