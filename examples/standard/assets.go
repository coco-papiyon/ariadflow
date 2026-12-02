// Package standard embeds the example assets used by ariadflow init.
package standard

import "embed"

//go:embed poller.yaml all:.conductor all:.agents
var Files embed.FS
