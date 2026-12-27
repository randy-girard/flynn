package netpolicy

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Every engine has the key of discoverd and can write any registration in
// flynn-net-data, also over that of another engine or with the address of a node.
// No engine has the key of the host API (HostTrusted). So flynn-host signs what it
// registers for an engine, and the other hosts can tell it from the rest.

// MetaDatastoreSig is flynn-net-data instance meta with the signature.
const MetaDatastoreSig = "flynn-datastore-sig"

// MetaDatastoreSince is flynn-net-data instance meta with the time, in Unix
// milliseconds, at which the engine got its address. An address is used again after
// its engine is gone, and everybody can keep the old registration with its
// signature. The newest one for an address counts.
const MetaDatastoreSince = "flynn-datastore-since"

// signedMeta is what the signature says besides the address.
var signedMeta = []string{MetaDatastoreApp, MetaDatastoreSystem, MetaDatastorePorts, MetaDatastoreSince}

// SignedDatastoreMeta is the part of meta that flynn-host signed, and the signature. The
// rest can be from anybody.
func SignedDatastoreMeta(meta map[string]string) map[string]string {
	signed := map[string]string{MetaDatastoreSig: meta[MetaDatastoreSig]}
	for _, k := range signedMeta {
		if v, ok := meta[k]; ok {
			signed[k] = v
		}
	}
	return signed
}

// SignDatastore signs meta, which flynn-host registers for the engine that has the
// address ip since then. Without a host key there is no signature.
func SignDatastore(meta map[string]string, key string, ip net.IP, since time.Time) {
	if key == "" {
		return
	}
	meta[MetaDatastoreSince] = strconv.FormatInt(since.UnixMilli(), 10)
	meta[MetaDatastoreSig] = datastoreSig(meta, key, ip)
}

func datastoreSig(meta map[string]string, key string, ip net.IP) string {
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%s %q", MetaDatastoreSig, ip.String())
	for _, k := range signedMeta {
		fmt.Fprintf(mac, " %q", meta[k])
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// DatastoreSigned reports whether a flynn-host with this key signed meta as the
// registration of ip, and since when the engine has the address.
func DatastoreSigned(meta map[string]string, key string, ip net.IP) (since int64, ok bool) {
	if key == "" || meta[MetaDatastoreSig] == "" || !hmac.Equal([]byte(meta[MetaDatastoreSig]), []byte(datastoreSig(meta, key, ip))) {
		return 0, false
	}
	since, err := strconv.ParseInt(meta[MetaDatastoreSince], 10, 64)
	return since, err == nil
}
