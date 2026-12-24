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
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/TencentBlueKing/bk-cli/cmd/system/testutil"
	"github.com/TencentBlueKing/bk-cli/internal/output"
	systemcmd "github.com/TencentBlueKing/bk-cli/internal/systemcmd"
)

func testFlatAIDevZip(mdBody string, extraFiles map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("SKILL.md")
	Expect(err).NotTo(HaveOccurred())
	_, err = w.Write([]byte(mdBody))
	Expect(err).NotTo(HaveOccurred())
	for name, body := range extraFiles {
		fw, fErr := zw.Create(name)
		Expect(fErr).NotTo(HaveOccurred())
		_, fErr = fw.Write([]byte(body))
		Expect(fErr).NotTo(HaveOccurred())
	}
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

func testMarketSkillZipWithBody(mdBody string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("demo/SKILL.md")
	Expect(err).NotTo(HaveOccurred())
	_, err = w.Write([]byte(mdBody))
	Expect(err).NotTo(HaveOccurred())
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

func buildTestDeps(dryRun, insecure bool) systemcmd.BuildDeps {
	deps := testutil.BuildDeps(dryRun)
	deps.IsInsecure = func() bool { return insecure }
	return deps
}

var _ = Describe("AIDev skill install and skills update commands", func() {
	var dir string

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "aidev-skill-cmd-*")
		Expect(err).NotTo(HaveOccurred())
		dir, err = filepath.EvalSymlinks(dir)
		Expect(err).NotTo(HaveOccurred())
		GinkgoT().Setenv("BK_CLI_CONFIG_DIR", filepath.Join(dir, "config"))
		DeferCleanup(func() { _ = os.RemoveAll(dir) })
	})

	It("installs flat AIDev skill archives, maps openclaw directories, and skips unchanged repeats", func() {
		archiveBytes := testFlatAIDevZip("# AIDev Skill v1\nBody", map[string]string{
			"scripts/run.sh": "echo v1",
		})
		archiveServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("X-Bkapi-Authorization")).To(BeEmpty())
			Expect(r.Header.Get("Authorization")).To(BeEmpty())
			_, _ = w.Write(archiveBytes)
		}))
		DeferCleanup(archiveServer.Close)

		gwServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("X-Bkapi-Authorization")).NotTo(BeEmpty())
			switch r.URL.Path {
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data": map[string]any{
						"page":      1,
						"num_pages": 1,
						"count":     2,
						"results": []map[string]any{
							{"id": 1, "skill_code": "ops-helper-extra", "version": "9.9.9", "space_id": "sp1"},
							{"id": 12, "skill_code": "ops-helper", "version": "1.0.0", "space_id": "sp1"},
						},
					},
				})
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/12/download/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data":   map[string]any{"url": archiveServer.URL + "/ops-helper.zip", "download_count": 1},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(gwServer.Close)
		GinkgoT().Setenv("HOME", dir)
		Expect(testutil.SetupTestContext(gwServer.URL)).To(Succeed())

		env, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			"aidev:ops-helper",
			"--agent",
			"openclaw",
			"-g",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(env.OK).To(BeTrue())
		Expect(env.Data).To(HaveKeyWithValue("source", "aidev:ops-helper"))
		Expect(env.Data).To(HaveKeyWithValue("version", "1.0.0"))
		Expect(env.Data).To(HaveKeyWithValue("name", "ops-helper"))
		Expect(env.Data).To(HaveKeyWithValue("state", "installed"))
		installedDir := filepath.Join(dir, ".openclaw", "skills", "ops-helper")
		Expect(env.Data).To(HaveKeyWithValue("path", installedDir))
		Expect(os.ReadFile(filepath.Join(installedDir, "SKILL.md"))).To(ContainSubstring("AIDev Skill v1"))

		// Repeat install reports unchanged.
		env2, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			"aidev:ops-helper",
			"--agent",
			"openclaw",
			"-g",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(env2.Data).To(HaveKeyWithValue("state", "unchanged"))

		// Project-scope openclaw directory mapping.
		projTarget, err := installDirectory(skillInstallOptions{agent: "openclaw"})
		Expect(err).NotTo(HaveOccurred())
		Expect(projTarget).To(HaveSuffix(filepath.Join(".openclaw", "skills")))
	})

	It("previews AIDev install on dry-run without sending network requests and validates flags", func() {
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests++
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(server.Close)
		Expect(testutil.SetupTestContext(server.URL)).To(Succeed())

		target := filepath.Join(dir, "preview-target")
		env, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(true, false)),
			"aidev:sp-a/ops-helper",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(env.DryRun).To(BeTrue())
		Expect(env.Request).NotTo(BeNil())
		Expect(env.Data).To(HaveKeyWithValue("source", "aidev:ops-helper"))
		Expect(env.Data).To(HaveKeyWithValue("space_id", "sp-a"))
		Expect(env.Data).To(HaveKeyWithValue("dir", target))
		Expect(env.Data).To(HaveKeyWithValue("mode", "copy"))
		Expect(requests).To(BeZero())
		Expect(target).NotTo(BeADirectory())

		// Reject incompatible flags before hitting the network.
		for _, tc := range []struct {
			args []string
			code string
		}{
			{args: []string{"aidev:ops-helper", "--skill", "ops-helper", "--dir", target}, code: "invalid_argument"},
			{args: []string{"aidev:ops-helper", "--version", "1.0.0", "--dir", target}, code: "invalid_argument"},
			{args: []string{"aidev:ops-helper", "--ref", "main", "--dir", target}, code: "invalid_source"},
		} {
			_, err = runMarketCommand(newSkillsInstallCmd(buildTestDeps(false, false)), tc.args...)
			var cli *output.CLIError
			Expect(errors.As(err, &cli)).To(BeTrue())
			Expect(cli.Code).To(Equal(tc.code))
		}
		Expect(requests).To(BeZero())
	})

	It("rejects plain HTTP temporary download URLs unless --insecure is passed", func() {
		plainArchive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(testFlatAIDevZip("# Plain HTTP", nil))
		}))
		DeferCleanup(plainArchive.Close)

		gwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data": map[string]any{
						"page": 1, "num_pages": 1, "count": 1,
						"results": []map[string]any{
							{"id": 5, "skill_code": "plain-skill", "version": "1.0.0", "space_id": "s1"},
						},
					},
				})
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/5/download/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data":   map[string]any{"url": plainArchive.URL + "/plain.zip"},
				})
			}
		}))
		DeferCleanup(gwServer.Close)
		Expect(testutil.SetupTestContext(gwServer.URL)).To(Succeed())

		target := filepath.Join(dir, "skills")
		_, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, false)),
			"aidev:plain-skill",
			"--dir",
			target,
		)
		var cli *output.CLIError
		Expect(errors.As(err, &cli)).To(BeTrue())
		Expect(cli.Code).To(Equal("unsafe_download_url"))

		// With --insecure, plain HTTP download is allowed.
		env, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			"aidev:plain-skill",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(env.Data).To(HaveKeyWithValue("state", "installed"))
	})

	It("updates tracked AIDev, SkillHub, and local skills safely and blocks local edits unless forced", func() {
		aidevVersion := "1.0.0"
		aidevZip := testFlatAIDevZip("# v1", map[string]string{"old.txt": "v1"})
		hubVersion := "1.0.0"
		hubZip := testMarketSkillZipWithBody("---\nname: demo\ndescription: Hub v1\n---\n# v1")

		archiveServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(aidevZip)
		}))
		DeferCleanup(archiveServer.Close)

		gwServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data": map[string]any{
						"page": 1, "num_pages": 1, "count": 1,
						"results": []map[string]any{
							{"id": 21, "skill_code": "aidev-one", "version": aidevVersion, "space_id": "sp1"},
						},
					},
				})
			case "/bk-aidev/prod/openapi/aidev/private/v1/skills/21/download/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data":   map[string]any{"url": archiveServer.URL + "/aidev-one.zip"},
				})
			case "/bk-apigateway/prod/api/v2/open/skills/p_demo/download/":
				w.Header().Set("Content-Disposition", `attachment;filename="p_demo-`+hubVersion+`.zip"`)
				_, _ = w.Write(hubZip)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(gwServer.Close)
		Expect(testutil.SetupTestContext(gwServer.URL)).To(Succeed())

		target := filepath.Join(dir, "installed")
		_, err := runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			"aidev:aidev-one",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		_, err = runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			"skillhub:p_demo",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())

		// Local skill installation for local update coverage.
		localSrc := filepath.Join(dir, "local-src")
		Expect(os.MkdirAll(localSrc, 0o755)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(localSrc, "SKILL.md"),
			[]byte("---\nname: local-one\ndescription: Local v1\n---\n# v1"),
			0o644,
		)).To(Succeed())
		_, err = runMarketCommand(
			newSkillsInstallCmd(buildTestDeps(false, true)),
			localSrc,
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())

		// Dry-run single and batch updates without touching network.
		drySingle, err := runMarketCommand(
			newSkillsUpdateCmd(buildTestDeps(true, true)),
			"aidev-one",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(drySingle.DryRun).To(BeTrue())
		Expect(drySingle.Data).To(HaveKeyWithValue("current_version", "1.0.0"))

		dryAll, err := runMarketCommand(newSkillsUpdateCmd(buildTestDeps(true, true)), "--dir", target)
		Expect(err).NotTo(HaveOccurred())
		Expect(dryAll.DryRun).To(BeTrue())
		Expect(dryAll.Data.(map[string]any)["targets"]).To(HaveLen(3))

		// Unchanged single update when upstream has not changed.
		sameEnv, err := runMarketCommand(
			newSkillsUpdateCmd(buildTestDeps(false, true)),
			"aidev-one",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(sameEnv.Data).To(HaveKeyWithValue("state", "unchanged"))

		// Bump upstream versions for AIDev and SkillHub, and edit local source.
		aidevVersion = "2.0.0"
		aidevZip = testFlatAIDevZip("# v2", map[string]string{"new.txt": "v2"})
		hubVersion = "2.0.0"
		hubZip = testMarketSkillZipWithBody("---\nname: demo\ndescription: Hub v2\n---\n# v2")
		Expect(os.WriteFile(
			filepath.Join(localSrc, "SKILL.md"),
			[]byte("---\nname: local-one\ndescription: Local v2\n---\n# v2"),
			0o644,
		)).To(Succeed())

		// Single update cleanly upgrades AIDev skill without --force and removes stale files.
		upEnv, err := runMarketCommand(
			newSkillsUpdateCmd(buildTestDeps(false, true)),
			"aidev-one",
			"--dir",
			target,
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(upEnv.Data).To(HaveKeyWithValue("state", "updated"))
		Expect(upEnv.Data).To(HaveKeyWithValue("previous_version", "1.0.0"))
		Expect(upEnv.Data).To(HaveKeyWithValue("version", "2.0.0"))
		Expect(filepath.Join(target, "aidev-one", "old.txt")).NotTo(BeAnExistingFile())
		Expect(filepath.Join(target, "aidev-one", "new.txt")).To(BeAnExistingFile())

		// Modify installed AIDev skill locally -> single update rejects, batch update reports partial failure.
		Expect(os.WriteFile(filepath.Join(target, "aidev-one", "new.txt"), []byte("edited"), 0o644)).To(Succeed())
		_, err = runMarketCommand(newSkillsUpdateCmd(buildTestDeps(false, true)), "aidev-one", "--dir", target)
		var cli *output.CLIError
		Expect(errors.As(err, &cli)).To(BeTrue())
		Expect(cli.Code).To(Equal("locally_modified"))

		// Batch update upgrades demo (skillhub) and local-one (local), while failing aidev-one cleanly.
		batchEnv, err := runMarketCommand(newSkillsUpdateCmd(buildTestDeps(false, true)), "--dir", target)
		Expect(err).NotTo(HaveOccurred())
		Expect(batchEnv.OK).To(BeFalse())
		batchData := batchEnv.Data.(map[string]any)
		Expect(batchData["updated"]).To(BeNumerically("==", 2))
		Expect(batchData["failed"]).To(BeNumerically("==", 1))
		Expect(os.ReadFile(filepath.Join(target, "aidev-one", "new.txt"))).To(Equal([]byte("edited")))

		// Single update with --force overwrites local edit.
		forcedEnv, err := runMarketCommand(
			newSkillsUpdateCmd(buildTestDeps(false, true)),
			"aidev-one",
			"--dir",
			target,
			"--force",
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(forcedEnv.Data).To(HaveKeyWithValue("state", "updated"))
		Expect(os.ReadFile(filepath.Join(target, "aidev-one", "new.txt"))).To(Equal([]byte("v2")))

		// Missing and untracked targets fail cleanly.
		_, err = runMarketCommand(newSkillsUpdateCmd(buildTestDeps(false, true)), "missing", "--dir", target)
		Expect(errors.As(err, &cli)).To(BeTrue())
		Expect(cli.Code).To(Equal("skill_not_found"))

		Expect(os.MkdirAll(filepath.Join(target, "untracked"), 0o755)).To(Succeed())
		_, err = runMarketCommand(newSkillsUpdateCmd(buildTestDeps(false, true)), "untracked", "--dir", target)
		Expect(errors.As(err, &cli)).To(BeTrue())
		Expect(cli.Code).To(Equal("not_tracked"))

		// Conflicting flags rejected.
		_, err = runMarketCommand(
			newSkillsUpdateCmd(buildTestDeps(false, true)),
			"--dir",
			target,
			"--agent",
			"openclaw",
		)
		Expect(errors.As(err, &cli)).To(BeTrue())
		Expect(cli.Code).To(Equal("invalid_argument"))
	})
})
