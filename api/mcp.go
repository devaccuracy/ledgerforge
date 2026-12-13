/*
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package api

import (
	"github.com/devaccuracy/ledgerforge/config"
	"github.com/devaccuracy/ledgerforge/internal/mcpserver"
	"github.com/gin-gonic/gin"
	"github.com/sirupsen/logrus"
)

func mcpPathFromConfig(conf *config.Configuration) (string, error) {
	if conf == nil {
		return "/mcp", nil
	}
	return config.NormalizeMCPPath(conf.MCP.Path)
}

// mountMCP mounts the stateless Streamable HTTP MCP transport when MCP is
// enabled in configuration. Authentication and principal propagation are
// enforced by AuthMiddleware before requests reach the MCP handler, and
// RequireAuth is always true so requests without a principal fail closed.
func (a Api) mountMCP(router *gin.Engine) {
	if a.ledgerforge == nil {
		return
	}
	conf, err := config.Fetch()
	if err != nil || conf == nil || !conf.MCP.Enabled {
		return
	}
	path, err := mcpPathFromConfig(conf)
	if err != nil {
		logrus.WithError(err).Error("invalid mcp.path; skipping remote MCP mount")
		return
	}
	server := mcpserver.New(a.ledgerforge, mcpserver.Options{
		Version:     "1.1.0",
		AllowWrites: conf.MCP.AllowWrites,
		RequireAuth: true,
	})
	handler := gin.WrapH(server.HTTPHandler())
	router.POST(path, handler)
	router.GET(path, handler)
	router.DELETE(path, handler)
}
