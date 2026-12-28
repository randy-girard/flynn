package main

// jobTCPLimits are the kernel settings of a job's own network that say when a TCP connection to
// a peer that is gone ends. With those of Linux it takes about 15 minutes when something was
// sent, and 2 hours when the job only waits, for a client that asks for keepalives. An app with
// an open connection to a database whose host is lost then hangs long after a follower has
// taken over (DATA-167).
func jobTCPLimits() map[string]string {
	return map[string]string{
		// About 100 seconds, the least that RFC 1122 allows.
		"net.ipv4.tcp_retries2": "8",
		// Two minutes: most database clients and servers turn keepalives on.
		"net.ipv4.tcp_keepalive_time":   "60",
		"net.ipv4.tcp_keepalive_intvl":  "10",
		"net.ipv4.tcp_keepalive_probes": "6",
	}
}
