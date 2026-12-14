// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/obot-platform/terraform-provider-obot/internal/client"
)

// tunnelAssignmentMinVersion is the first Obot release with the tunnel
// assignment API.
const tunnelAssignmentMinVersion = "v0.30.0"

// tunnelAssignmentSupported reports whether an Obot server version has the
// tunnel assignment API. Only a release that parses and is older than
// v0.30.0 is refused, git-describe strings built on an older release
// and "-dirty" ones included (v0.29.1-2b72c138-dirty is a published v0.29.1
// image). A version the provider cannot
// judge is allowed: development builds of Obot main report no version, a
// 0.0.0-dev version, or text that is not a version, and
// refusing them would stop CI against main from exercising the resource. A
// server that really lacks the API still fails on its own not-found answer,
// so allowing costs only a less clear message.
func tunnelAssignmentSupported(version string) bool {
	version = strings.TrimSpace(version)
	match := semverPattern.FindStringSubmatch(version)
	if match == nil || developmentVersionPattern.MatchString(version) {
		return true
	}
	// A prerelease of v0.30.0 sorts below it in semver but already has the API,
	// so compare the release numbers only.
	var core [3]int
	for i := range core {
		n, err := strconv.Atoi(match[i+1])
		if err != nil {
			return true
		}
		core[i] = n
	}
	return core[0] > 0 || core[1] >= 30
}

// requireTunnelAssignmentAPI adds an error when the Obot server is older than
// v0.30.0. Every operation calls it before any assignment request. With
// tolerateUnreadable, a version that cannot be fetched is not an error: Delete
// uses it so a failing /version cannot stop a destroy, and the delete request
// reports its own failure.
//
// It reports whether the version was read, so Delete can stop trusting a
// not-found answer when it was not.
func requireTunnelAssignmentAPI(ctx context.Context, conn *client.Client, diagnostics *diag.Diagnostics, tolerateUnreadable bool) (versionRead bool) {
	version, err := conn.ServerVersion(ctx)
	if err != nil {
		if tolerateUnreadable {
			return false
		}
		diagnostics.AddError("Error Reading Obot Version",
			"obot_mcp_tunnel_assignment requires Obot "+tunnelAssignmentMinVersion+" or later, and the provider could not read the server version. "+err.Error())
		return false
	}
	if !tunnelAssignmentSupported(version) {
		diagnostics.AddError("Obot Version Not Supported",
			fmt.Sprintf("obot_mcp_tunnel_assignment requires Obot %s or later; this server is %s.", tunnelAssignmentMinVersion, conn.Redact(version)))
	}
	return true
}
