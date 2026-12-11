package skill

import (
	"fmt"
	"path/filepath"
	"strings"

	gkconfig "github.com/gookit/config/v2"
	gkyaml "github.com/gookit/config/v2/yaml"
	sourcepkg "github.com/inhere/skillc/internal/domain/source"
	"github.com/inhere/skillc/internal/infra/fsx"
	"github.com/inhere/skillc/internal/infra/hashx"
)

type frontMatter struct {
	ID              string   `yaml:"id"`
	Name            string   `yaml:"name"`
	Description     string   `yaml:"description"`
	Version         string   `yaml:"version"`
	SupportedAgents []string `yaml:"supported_agents"`
	InstallEntry    string   `yaml:"install_entry"`
}

func ParseSkillMarkdown(content string, src sourcepkg.Source) (Skill, error) {
	parts := strings.SplitN(content, "---", 3)
	if len(parts) < 3 {
		return Skill{}, fmt.Errorf("missing front matter")
	}

	loader := gkconfig.NewEmpty("skill", gkconfig.WithTagName("yaml"))
	loader.AddDriver(gkyaml.Driver)
	if err := loader.LoadStrings(gkconfig.Yaml, parts[1]); err != nil {
		return Skill{}, err
	}

	var meta frontMatter
	if err := loader.Decode(&meta); err != nil {
		return Skill{}, err
	}
	if meta.ID == "" {
		meta.ID = meta.Name
	}
	if meta.ID == "" {
		return Skill{}, fmt.Errorf("skill id is required")
	}
	if meta.Name == "" {
		meta.Name = meta.ID
	}
	// id/install_entry 都来自第三方 SKILL.md 的前 matter，会作为路径参与安装
	if err := validateSkillID(meta.ID); err != nil {
		return Skill{}, err
	}
	if meta.Version == "" {
		meta.Version = fallbackVersion(content, src)
	}
	if meta.InstallEntry == "" {
		meta.InstallEntry = "."
	}
	if meta.InstallEntry != "." {
		if err := fsx.ValidateRelPath(meta.InstallEntry); err != nil {
			return Skill{}, fmt.Errorf("skill install_entry: %w", err)
		}
	}

	return Skill{
		ID:                meta.ID,
		Name:              meta.Name,
		Description:       meta.Description,
		Version:           meta.Version,
		SupportedAgents:   meta.SupportedAgents,
		SourceID:          src.ID,
		SourceName:        src.Name,
		SourceType:        src.Type,
		InstallEntry:      meta.InstallEntry,
		Path:              src.Path,
		Checksum:          hashx.SumString(content),
		SourceResolvedRef: src.ResolvedRef,
	}, nil
}

// validateSkillID 拒绝会逃出安装目录的 skill id。
// id 来自第三方 SKILL.md 的前 matter，最终作为安装目录名使用，因此不允许路径分隔符、
// 盘符或 "."/".." 这类特殊目录名。
func validateSkillID(id string) error {
	trimmed := strings.TrimSpace(id)
	switch trimmed {
	case "", ".", "..":
		return fmt.Errorf("invalid skill id %q", id)
	}
	if strings.ContainsAny(trimmed, `/\`) {
		return fmt.Errorf("skill id %q must not contain a path separator", id)
	}
	if filepath.VolumeName(trimmed) != "" || filepath.IsAbs(trimmed) {
		return fmt.Errorf("skill id %q must not be an absolute path", id)
	}
	return nil
}

func fallbackVersion(content string, src sourcepkg.Source) string {
	if src.Type == sourcepkg.TypeGit {
		if src.ResolvedRef != "" {
			return shortVersion(src.ResolvedRef)
		}
		if src.Ref != "" {
			return shortVersion(src.Ref)
		}
	}
	return shortVersion(hashx.SumString(content))
}

func shortVersion(value string) string {
	if len(value) <= 8 {
		return value
	}
	return value[:8]
}
