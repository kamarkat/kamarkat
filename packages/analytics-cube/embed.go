// Package analyticscube embeds the Cube Core runtime of the analytics
// capability (ADR-123 §7) for internal/platform/analytics and its consumers.
package analyticscube

import "embed"

// Files holds cube.js, server.js, package.json and package-lock.json.
//
//go:embed cube.js server.js package.json package-lock.json
var Files embed.FS
