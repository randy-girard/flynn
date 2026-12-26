package pluginapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Follow is the task behind <plugin>:follow (NEW-192). args are what comes after
// `task follow`: <resource> <app> [<runtime>] [--auto-failover]. The runtime has
// no option name, because the CLI sends the value of an action's append as it is.
// Any other argument is refused.
//
// base is the URL of the plugin's instances, and resourceEnv the variable in the
// answer that has the name of the new follower.
func Follow(args []string, out io.Writer, client *http.Client, base, resourceEnv string) error {
	var names []string
	var body struct {
		App          string `json:"app"`
		Runtime      string `json:"runtime,omitempty"`
		AutoFailover bool   `json:"auto_failover"`
	}
	for _, arg := range args {
		switch arg = strings.TrimSpace(arg); {
		case arg == "--auto-failover":
			body.AutoFailover = true
		case strings.HasPrefix(arg, "-") || len(names) == 3:
			return fmt.Errorf("unknown argument %q", arg)
		default:
			names = append(names, arg)
		}
	}
	if len(names) < 2 || names[0] == "" || names[1] == "" {
		return errors.New("follow needs a resource and an app: task follow <resource> <app> [<runtime>] [--auto-failover]")
	}
	leader := names[0]
	body.App = names[1]
	if len(names) == 3 {
		body.Runtime = names[2]
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := Do(client, http.MethodPost, base+"/"+leader+"/follow", "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var answer struct {
		Message string            `json:"message"`
		Env     map[string]string `json:"env"`
	}
	_ = json.Unmarshal(raw, &answer)
	if resp.StatusCode != http.StatusOK {
		if answer.Message == "" {
			answer.Message = strings.TrimSpace(string(raw))
		}
		return fmt.Errorf("follow %s: %s", resp.Status, answer.Message)
	}
	line := "started streaming follower "
	if name := strings.TrimSpace(answer.Env[resourceEnv]); name != "" {
		line += name + " "
	}
	line += "of " + leader + " for " + body.App
	if body.Runtime != "" {
		line += " with runtime " + body.Runtime
	}
	fmt.Fprintln(out, line)
	return nil
}
