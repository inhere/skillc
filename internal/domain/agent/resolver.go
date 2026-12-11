package agent

import (
	"fmt"
	"path/filepath"
	"strings"

	cfg "github.com/inhere/skillc/internal/domain/config"
	"github.com/inhere/skillc/internal/infra/fsx"
)

func ResolveInstallPath(config cfg.Config, baseDir string, agentName string, scope Scope) (string, error) {
	_, tool, ok := config.ResolveAgentTool(agentName)
	if !ok {
		return "", fmt.Errorf("unsupported agent: %s", agentName)
	}

	// baseDir 可能直接来自 web 管理端的 workdir 查询参数或请求体（其它入口是本地配置/当前目录），
	// 拒绝含 ".." 的写法，避免把安装目录算到别处。这也是 CodeQL go/path-injection 认的 guard。
	if strings.Contains(baseDir, "..") {
		return "", fmt.Errorf("work dir must not contain '..': %s", baseDir)
	}

	path := tool.GetUserDir()
	if scope == ScopeProject {
		path = tool.GetProjectDir()
	}

	expanded, err := fsx.ExpandPath(path, baseDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(expanded, "skills"), nil
}
