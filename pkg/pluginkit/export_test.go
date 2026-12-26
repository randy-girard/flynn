package pluginkit

import "time"

func SetRunShareWait(d time.Duration) (restore func()) {
	was := runShareWait
	runShareWait = d
	return func() { runShareWait = was }
}
