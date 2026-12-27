package bootstrap

import (
	"encoding/json"
	"fmt"

	"github.com/randy-girard/flynn/discoverd/client"
	"github.com/randy-girard/flynn/pkg/httphelper"
)

type MonitorMetadata struct {
	Enabled bool `json:"enabled,omitempty"`
	Hosts   int  `json:"hosts,omitempty"`
}

type ClusterMonitorAction struct {
	Enabled bool `json:"enabled"`
}

func init() {
	Register("cluster-monitor", &ClusterMonitorAction{})
}

func (c *ClusterMonitorAction) Run(s *State) error {
	data, err := json.Marshal(MonitorMetadata{
		Enabled: c.Enabled,
		Hosts:   len(s.Hosts),
	})
	if err != nil {
		fmt.Println("failed to encode cluster-monitor metadata")
		return err
	}
	service := discoverd.NewService("cluster-monitor")
	meta := &discoverd.ServiceMeta{}
	err = discoverd.DefaultClient.AddService("cluster-monitor", nil)
	if httphelper.IsObjectExistsError(err) {
		// Of an earlier run or an attempt whose answer was lost, perhaps with metadata.
		if meta, err = service.GetMeta(); httphelper.IsObjectNotFoundError(err) {
			meta, err = &discoverd.ServiceMeta{}, nil
		}
	}
	if err != nil {
		return err
	}
	meta.Data = data
	return service.SetMeta(meta)
}
