package docker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/danielbodart/portical/internal/pinhole"
)

// PinholeCommand is the hidden command a helper container runs to open and
// close pinholes from inside another container's network.
//
// Not the relay, which carries one request. Which addresses the container has
// and which router it would use can only be seen from in there, and a helper
// for every request would be several for every port.
const PinholeCommand = "pinhole"

// PinholesIn does pinhole jobs from inside the network of whichever container
// is named, one helper to a job. image is Portical's own; "" is
// DefaultHelperImage.
func PinholesIn(client *Client, image string) func(ctx context.Context, container string, job pinhole.Job) pinhole.Result {
	if image == "" {
		image = DefaultHelperImage
	}
	return func(ctx context.Context, container string, job pinhole.Job) pinhole.Result {
		data, err := json.Marshal(job)
		if err != nil {
			return pinhole.Result{Error: err.Error()}
		}
		ctx, cancel := context.WithTimeout(ctx, RelayRequestTimeout)
		defer cancel()
		output, err := client.RunInNetworkOf(ctx, container, image, []string{PinholeCommand, base64.StdEncoding.EncodeToString(data)})
		var result pinhole.Result
		if err == nil {
			err = unframe(output, &result)
		}
		if err != nil {
			return pinhole.Result{Error: explain(err.Error(), container, image)}
		}
		return result
	}
}

var containerID = regexp.MustCompile(`[0-9a-f]{64}`)

// explain is why a helper did not do its job, the same each time it is for the
// same reason: trouble is logged when it changes, and every helper has an id
// of its own.
func explain(reason, container, image string) string {
	switch {
	case strings.Contains(reason, "'"+PinholeCommand+"' is not a command"):
		return fmt.Sprintf("%s is too old to open pinholes - pull it again, or name this version's image with --helper-image", image)
	case strings.Contains(reason, "No such container"), strings.Contains(reason, "non running container"):
		return container + " is not running"
	}
	return containerID.ReplaceAllString(reason, "<helper>")
}

// RunPinhole is PinholeCommand: it does the job in payload and reports the
// result on stdout, framed as the relay's is.
func RunPinhole(ctx context.Context, payload string, stdout io.Writer, local pinhole.Local) int {
	var job pinhole.Job
	var result pinhole.Result
	data, err := base64.StdEncoding.DecodeString(payload)
	if err == nil {
		err = json.Unmarshal(data, &job)
	}
	if err != nil {
		result.Error = "unreadable pinhole job: " + err.Error()
	} else {
		result = local.Run(ctx, job)
	}
	frame(stdout, result)
	return 0
}
