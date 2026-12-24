/*
 * TencentBlueKing is pleased to support the open source community by making
 * 蓝鲸智云 - bk-cli (BlueKing - Cli) available.
 * Copyright (C) Tencent. All rights reserved.
 * Licensed under the MIT License (the "License"); you may not use this file except
 * in compliance with the License. You may obtain a copy of the License at
 *
 *     http://opensource.org/licenses/MIT
 *
 * Unless required by applicable law or agreed to in writing, software distributed under
 * the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND,
 * either express or implied. See the License for the specific language governing permissions and
 * limitations under the License.
 *
 * We undertake not to change the open source license (MIT license) applicable
 * to the current version of the project delivered to anyone in the future.
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/TencentBlueKing/bk-cli/internal/output"
	"github.com/TencentBlueKing/bk-cli/internal/skillpkg"
	"github.com/TencentBlueKing/bk-cli/internal/skillsource"
	syslib "github.com/TencentBlueKing/bk-cli/internal/system"
	systemcmd "github.com/TencentBlueKing/bk-cli/internal/systemcmd"
)

type skillInstallOptions struct {
	skill, agent, dir, ref, version, stage string
	global, force, copy                    bool
	headers                                []string
}

func newSkillsInstallCmd(deps systemcmd.BuildDeps) *cobra.Command {
	var opts skillInstallOptions
	cmd := &cobra.Command{
		Use:   "install <source>",
		Short: "Install a complete Skill from AIDev, marketplace, GitHub or a local directory/zip",
		Args:  cobra.ExactArgs(1),
		Long: `Copy a complete Skill into an agent directory, without executing its scripts.
Default: project .agents/skills (user ~/.agents/skills with -g). Codex, Cursor,
Gemini CLI and GitHub Copilot share this location. Use --agent claude-code for
.claude/skills, --agent openclaw for .openclaw/skills, -g for user scope, or
--dir for a custom parent directory.
Multiple skills require --skill. Names take priority over bare directory aliases;
use --skill ./path to select a directory explicitly, or --skill . for the root.
The installer records its own source/version/hash, skips identical installations,
and requires --force for different sources or modified files. Use ` + "`skills update`" + `
for safe same-source upgrades. It does not restore or update upstream
skills-lock.json files. --copy is accepted; all installs copy.`,
		Example: `  bk-cli skills install aidev:my-skill --agent cursor
  bk-cli skills install aidev:my-skill --agent openclaw -g
  bk-cli skills install skillhub:p_bk-apigateway-skill-creator --agent codex
  bk-cli skills install TencentBlueKing/bk-cli --skill bk-cli-shared --agent claude-code
  bk-cli skills install ./downloaded.zip --dir ./agent-skills
  bk-cli --dry-run skills install ./local-skill -g`,
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := validateInstallFlags(cmd); err != nil {
			return err
		}
		if opts.dir != "" && (cmd.Flags().Changed("agent") || cmd.Flags().Changed("global")) {
			return output.UserError(
				"invalid_argument",
				"--dir cannot be combined with --agent or --global",
				"",
			)
		}
		target, err := installDirectory(opts)
		if err != nil {
			return err
		}
		source, err := resolveInstallSource(cmd, args[0], opts)
		if err != nil {
			return err
		}
		dryRun := deps.IsDryRun != nil && deps.IsDryRun()
		if !dryRun {
			if err := skillpkg.CheckDirectory(target); err != nil {
				return skillError(err, false)
			}
		}
		if dryRun && source.Kind != skillsource.KindHub && source.Kind != skillsource.KindAIDev {
			return output.WriteCommandEnvelope(
				cmd,
				&output.Envelope{
					OK:     true,
					DryRun: true,
					Data: map[string]any{
						"source": source.StableID,
						"ref":    source.Ref,
						"skill":  opts.skill,
						"dir":    target,
						"mode":   "copy",
					},
				},
			)
		}
		install := func(pkg *skillpkg.Package, version string) (any, error) {
			if opts.skill != "" && pkg.Name != opts.skill &&
				source.Kind == skillsource.KindZIP {
				return nil, output.UserError(
					"skill_not_found",
					fmt.Sprintf("package contains %q, requested %q", pkg.Name, opts.skill),
					"",
				)
			}
			result, err := pkg.Install(target, opts.force, source.StableID, version)
			if err != nil {
				return nil, skillError(err, source.Kind == skillsource.KindHub)
			}
			return map[string]any{
				"source":      source.StableID,
				"version":     version,
				"name":        result.Name,
				"hash":        result.Hash,
				"path":        result.Path,
				"files":       result.Files,
				"mode":        "copy",
				"state":       result.Status,
				"overwritten": result.Overwritten,
			}, nil
		}
		if source.Kind == skillsource.KindAIDev {
			return executeAIDevInstall(cmd, deps, source, target, opts, install)
		}
		if source.Kind == skillsource.KindHub {
			runtime, err := systemcmd.ResolveRuntime(deps)
			if err != nil {
				return err
			}
			return executeMarketDownload(
				cmd,
				runtime,
				marketDownload{
					id:  source.Location,
					dir: target,
					plan: map[string]any{
						"dir":    target,
						"source": source.StableID,
						"mode":   "copy",
					},
					version: opts.version,
					stage:   opts.stage,
					headers: opts.headers,
				},
				install,
			)
		}
		directory := source.Location
		version := "local"
		if source.Kind == skillsource.KindGitHub {
			if deps.IsVerbose != nil && deps.IsVerbose() {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Fetching GitHub Skill source")
			}
			checkout, err := skillsource.FetchGitHub(cmd.Context(), source)
			if err != nil {
				return output.SystemError(
					"skill_source_error",
					err.Error(),
					"Check git installation, network and existing Git authentication",
				)
			}
			defer func() { _ = checkout.Cleanup() }()
			directory = checkout.Directory
			version = checkout.Commit
			if checkout.Source != "" {
				source.StableID = checkout.Source
			}
		}
		pkg, err := openInstallPackage(source, directory, opts.skill)
		if err != nil {
			return err
		}
		defer func() { _ = pkg.Close() }()
		data, err := install(pkg, version)
		if err != nil {
			return err
		}
		return output.WriteCommandEnvelope(cmd, output.SuccessData(data))
	}
	cmd.Flags().StringVar(
		&opts.skill,
		"skill",
		"",
		"Select a name or directory; ./path selects a directory, . selects root (GitHub/local); not for Hub",
	)
	cmd.Flags().StringVar(
		&opts.agent,
		"agent",
		"",
		"Target agent: codex, cursor, gemini-cli, github-copilot, claude-code or openclaw; default .agents/skills",
	)
	cmd.Flags().BoolVarP(&opts.global, "global", "g", false, "Use user scope instead of project scope")
	cmd.Flags().StringVar(&opts.dir, "dir", "", "Custom parent directory (exclusive with --agent/--global)")
	cmd.Flags().StringVar(&opts.ref, "ref", "", "GitHub branch, tag or commit; disambiguates tree URLs")
	cmd.Flags().StringVar(&opts.version, "version", "", "Marketplace version; omitted installs the online version")
	cmd.Flags().BoolVar(
		&opts.copy,
		"copy",
		false,
		"Compatibility flag; installs always copy the complete directory",
	)
	cmd.Flags().BoolVar(&opts.force, "force", false, "Replace conflicting or locally modified installations")
	systemcmd.AddCommonRequestFlagsWithoutBody(cmd, &opts.stage, &opts.headers)
	return cmd
}

func openInstallPackage(source skillsource.Source, directory, selected string) (*skillpkg.Package, error) {
	var err error
	var pkg *skillpkg.Package
	if source.Kind == skillsource.KindZIP {
		pkg, err = skillpkg.OpenZip(directory)
	} else {
		candidates, discoverErr := skillsource.Discover(directory, selected)
		if discoverErr != nil {
			code := "skill_not_found"
			if errors.Is(discoverErr, skillsource.ErrSelectionRequired) {
				code = "skill_selection_required"
			}
			return nil, output.UserError(code, discoverErr.Error(), "")
		}
		if len(candidates) != 1 {
			names, err := skillsource.CandidateChoices(directory, candidates)
			if err != nil {
				return nil, output.UserError("invalid_source", err.Error(), "")
			}
			return nil, output.UserError(
				"skill_selection_required",
				"Select one Skill: "+strings.Join(names, ", "),
				"Repeat with --skill ./<relative-path> (or --skill . for the root)",
			)
		}
		pkg, err = skillpkg.OpenLocal(candidates[0].Directory)
	}
	if err != nil {
		if source.Kind == skillsource.KindLocal || source.Kind == skillsource.KindZIP {
			if errors.Is(err, skillpkg.ErrInvalidPackage) ||
				errors.Is(err, skillpkg.ErrUnsafePath) ||
				errors.Is(err, os.ErrNotExist) {
				return nil, output.UserError(
					"invalid_source",
					err.Error(),
					"Check the local Skill contents and tracking metadata",
				)
			}
		}
		return nil, skillError(err, false)
	}
	return pkg, nil
}

func installDirectory(opts skillInstallOptions) (string, error) {
	if opts.dir != "" {
		dir, err := skillpkg.ExpandPath(opts.dir)
		if err != nil {
			return "", skillError(err, false)
		}
		return dir, nil
	}
	relative := ".agents/skills"
	switch opts.agent {
	case "", "codex", "cursor", "gemini-cli", "github-copilot":
	case "claude-code":
		relative = ".claude/skills"
	case "openclaw":
		relative = ".openclaw/skills"
	default:
		return "", output.UserError(
			"invalid_argument",
			"--agent must be codex, cursor, gemini-cli, github-copilot, claude-code or openclaw",
			"Use --dir for another agent",
		)
	}
	if opts.global {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", skillError(err, false)
		}
		relative = filepath.Join(home, relative)
	}
	absolute, err := filepath.Abs(relative)
	if err != nil {
		return "", skillError(err, false)
	}
	return absolute, nil
}

func validateInstallFlags(cmd *cobra.Command) error {
	for _, flag := range []string{"skill", "agent", "dir", "ref", "version"} {
		if cmd.Flags().Changed(flag) {
			value, _ := cmd.Flags().GetString(flag)
			if strings.TrimSpace(value) == "" {
				return output.UserError("invalid_argument", "--"+flag+" cannot be empty", "")
			}
		}
	}
	return nil
}

func resolveInstallSource(cmd *cobra.Command, input string, opts skillInstallOptions) (skillsource.Source, error) {
	source, err := skillsource.Parse(input, opts.ref)
	if err != nil {
		return skillsource.Source{}, output.UserError(
			"invalid_source",
			err.Error(),
			"Use aidev:<skill_code>, skillhub:<id>, owner/repo, a GitHub URL, or a local directory/zip",
		)
	}
	if source.Kind == skillsource.KindHub && cmd.Flags().Changed("skill") {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--skill is not supported for SkillHub sources; each download contains one Skill",
			"",
		)
	}
	if source.Kind == skillsource.KindAIDev && cmd.Flags().Changed("skill") {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--skill is not supported for AIDev sources; each skill_code identifies one Skill",
			"",
		)
	}
	if source.Kind == skillsource.KindAIDev && opts.version != "" {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--version is not yet supported for AIDev sources; omit it to install the latest version",
			"",
		)
	}
	if source.Kind != skillsource.KindHub && opts.version != "" {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--version is only supported for marketplace sources",
			"Use --ref for GitHub",
		)
	}
	if source.Kind != skillsource.KindGitHub && opts.ref != "" {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--ref is only supported for GitHub sources",
			"",
		)
	}
	if source.Kind != skillsource.KindHub && source.Kind != skillsource.KindAIDev &&
		(cmd.Flags().Changed("stage") || cmd.Flags().Changed("header")) {
		return skillsource.Source{}, output.UserError(
			"invalid_argument",
			"--stage and --header are only supported for marketplace and AIDev sources",
			"",
		)
	}
	return source, nil
}

func executeAIDevInstall(
	cmd *cobra.Command,
	deps systemcmd.BuildDeps,
	source skillsource.Source,
	target string,
	opts skillInstallOptions,
	install func(*skillpkg.Package, string) (any, error),
) error {
	runtime, err := systemcmd.ResolveRuntime(deps)
	if err != nil {
		return err
	}
	if runtime.DryRun {
		spec, specErr := skillsource.PreviewAIDevListSpec(source.SpaceID, source.Location, opts.stage, opts.headers)
		if specErr != nil {
			return output.SystemError("request_error", specErr.Error(), "")
		}
		plan := map[string]any{
			"source":     source.StableID,
			"skill_code": source.Location,
			"dir":        target,
			"mode":       "copy",
		}
		if source.SpaceID != "" {
			plan["space_id"] = source.SpaceID
		}
		return systemcmd.ExecuteRequest(cmd, runtime, "skills install", spec, func(env *output.Envelope) error {
			env.Data = plan
			return nil
		})
	}
	pkg, version, err := acquireAIDevPackage(cmd.Context(), runtime, source, opts.stage, opts.headers)
	if err != nil {
		return err
	}
	defer func() { _ = pkg.Close() }()
	data, err := install(pkg, version)
	if err != nil {
		return err
	}
	return output.WriteCommandEnvelope(cmd, output.SuccessData(data))
}

func acquireAIDevPackage(
	ctx context.Context,
	runtime *syslib.Runtime,
	source skillsource.Source,
	stage string,
	headers []string,
) (*skillpkg.Package, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	client := skillsource.NewGatewayAIDevClient(runtime, stage, headers)
	artifact, err := skillsource.FetchAIDev(ctx, client, source, skillsource.AIDevFetchOptions{
		Download: skillsource.ArchiveDownloadOptions{
			AllowInsecureHTTP:  runtime.Insecure,
			InsecureSkipVerify: runtime.Insecure,
		},
	})
	if err != nil {
		return nil, "", mapAIDevFetchError(err)
	}
	defer artifact.Cleanup()
	pkg, err := skillpkg.OpenZipNormalized(artifact.ZipPath, source.Location)
	if err != nil {
		return nil, "", skillError(err, false)
	}
	return pkg, artifact.Version, nil
}

func mapAIDevFetchError(err error) error {
	var cliErr *output.CLIError
	if errors.As(err, &cliErr) {
		return err
	}
	if errors.Is(err, skillsource.ErrAIDevSkillNotFound) {
		return output.UserError(
			"skill_not_found",
			err.Error(),
			"Check skill_code and space permissions with `bk-cli aidev list_skills`",
		)
	}
	if errors.Is(err, skillsource.ErrAIDevSkillAmbiguous) {
		return output.UserError(
			"skill_selection_required",
			err.Error(),
			"Specify aidev:<space_id>/<skill_code>",
		)
	}
	if errors.Is(err, skillsource.ErrUnsafeDownloadURL) {
		return output.SystemError(
			"unsafe_download_url",
			err.Error(),
			"Ensure AIDev returns an HTTPS download URL; use --insecure only in trusted test environments",
		)
	}
	var apiErr *skillsource.AIDevAPIError
	if errors.As(err, &apiErr) {
		if apiErr.Status >= http.StatusBadRequest && apiErr.Status < http.StatusInternalServerError {
			return output.UserError(
				"aidev_api_error",
				apiErr.Error(),
				"Check context, credentials, and AIDev space permissions",
			)
		}
		return output.SystemError(
			"aidev_api_error",
			apiErr.Error(),
			"Check AIDev gateway status and network connectivity",
		)
	}
	return output.SystemError(
		"skill_source_error",
		err.Error(),
		"Check network connectivity and AIDev storage access",
	)
}
