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

package skillpkg_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/TencentBlueKing/bk-cli/internal/skillpkg"
)

func buildCustomZip(t GinkgoTInterface, entries []struct {
	name string
	body string
	mode fs.FileMode
},
) string {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		Expect(err).NotTo(HaveOccurred())
		if e.body != "" {
			_, err = w.Write([]byte(e.body))
			Expect(err).NotTo(HaveOccurred())
		}
	}
	Expect(zw.Close()).To(Succeed())
	file := filepath.Join(t.TempDir(), "custom.zip")
	Expect(os.WriteFile(file, buf.Bytes(), 0o600)).To(Succeed())
	return file
}

var _ = Describe("OpenZipNormalized", func() {
	It("installs flat root archives without frontmatter and detects unchanged re-installs", func() {
		archive := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: "# Legacy AIDev Skill\nDoes useful work.\n"},
			{name: "scripts/run.sh", body: "#!/bin/sh\necho ok\n", mode: 0o755},
			{name: "references/doc.md", body: "details"},
		})
		pkg, err := skillpkg.OpenZipNormalized(archive, "aidev-helper")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = pkg.Close() })
		Expect(pkg.Name).To(Equal("aidev-helper"))
		Expect(pkg.Files).To(Equal(3))

		target := GinkgoT().TempDir()
		res, err := pkg.Install(target, false, "aidev:aidev-helper", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(skillpkg.StatusInstalled))
		Expect(res.Path).To(Equal(filepath.Join(target, "aidev-helper")))
		Expect(os.ReadFile(filepath.Join(res.Path, "SKILL.md"))).To(ContainSubstring("Legacy AIDev Skill"))

		// Repeat install of the identical normalized package must report unchanged.
		res2, err := pkg.Install(target, false, "aidev:aidev-helper", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(res2.Status).To(Equal(skillpkg.StatusUnchanged))
	})

	It("normalizes single top-level directory archives and lowercase skill.md to targetName", func() {
		archive := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "custom-dir/", mode: fs.ModeDir | 0o755},
			{name: "custom-dir/skill.md", body: "---\nname: other-name\ndescription: Desc\n---\n# Hi"},
			{name: "custom-dir/assets/info.txt", body: "ok"},
		})
		pkg, err := skillpkg.OpenZipNormalized(archive, "my-aidev-skill")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = pkg.Close() })
		Expect(pkg.Name).To(Equal("my-aidev-skill"))
		Expect(pkg.Files).To(Equal(2))

		target := GinkgoT().TempDir()
		res, err := pkg.Install(target, false, "aidev:my-aidev-skill", "2.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(filepath.Join(res.Path, "SKILL.md")).To(BeAnExistingFile())
		Expect(filepath.Join(res.Path, "assets", "info.txt")).To(BeAnExistingFile())
	})

	It("normalizes lowercase skill.md at archive root and exact SKILL.md under a single top directory", func() {
		archive := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "skill.md", body: "# Flat lowercase"},
		})
		pkg, err := skillpkg.OpenZipNormalized(archive, "flat-lower")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = pkg.Close() })
		Expect(pkg.Name).To(Equal("flat-lower"))
		Expect(pkg.Files).To(Equal(1))

		subArchive := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "wrapper/SKILL.md", body: "# Sub exact"},
		})
		subPkg, err := skillpkg.OpenZipNormalized(subArchive, "sub-exact")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = subPkg.Close() })
		Expect(subPkg.Name).To(Equal("sub-exact"))

		_, err = skillpkg.OpenZipNormalized(filepath.Join(GinkgoT().TempDir(), "missing.zip"), "demo")
		Expect(err).To(HaveOccurred())
	})

	It("rejects invalid target names, missing or empty SKILL.md, ambiguous layouts, and unsafe entries", func() {
		validFlat := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: "# Valid"},
		})
		for _, badName := range []string{"", "a/b", "..", "CON", skillpkg.MetadataFilename} {
			_, err := skillpkg.OpenZipNormalized(validFlat, badName)
			Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue(), badName)
		}

		noSkillMD := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "README.md", body: "# No skill"},
		})
		_, err := skillpkg.OpenZipNormalized(noSkillMD, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())

		emptySkillMD := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: ""},
		})
		_, err = skillpkg.OpenZipNormalized(emptySkillMD, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())

		multiTop := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "a/SKILL.md", body: "# A"},
			{name: "b/README.md", body: "# B"},
		})
		_, err = skillpkg.OpenZipNormalized(multiTop, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())

		traversal := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: "# A"},
			{name: "../escape.txt", body: "bad"},
		})
		_, err = skillpkg.OpenZipNormalized(traversal, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())

		symlinkArchive := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: "# A"},
			{name: "link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777},
		})
		_, err = skillpkg.OpenZipNormalized(symlinkArchive, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())

		reservedMeta := buildCustomZip(GinkgoT(), []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: "# A"},
			{name: skillpkg.MetadataFilename, body: "{}"},
		})
		_, err = skillpkg.OpenZipNormalized(reservedMeta, "demo")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())
	})
})

var _ = Describe("Update, ReadInstalled, and ListInstalled", func() {
	makeNormalized := func(code, mdBody, extraFile string) *skillpkg.Package {
		entries := []struct {
			name string
			body string
			mode fs.FileMode
		}{
			{name: "SKILL.md", body: mdBody},
		}
		if extraFile != "" {
			entries = append(entries, struct {
				name string
				body string
				mode fs.FileMode
			}{name: extraFile, body: "extra"})
		}
		archive := buildCustomZip(GinkgoT(), entries)
		pkg, err := skillpkg.OpenZipNormalized(archive, code)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = pkg.Close() })
		return pkg
	}

	It("upgrades clean same-source installations, removes stale files, and skips identical updates", func() {
		target := GinkgoT().TempDir()
		v1 := makeNormalized("demo-skill", "# v1", "old.txt")
		res1, err := v1.Install(target, false, "aidev:demo-skill", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(res1.Status).To(Equal(skillpkg.StatusInstalled))

		// Identical update returns unchanged.
		sameRes, err := v1.Update(target, false, "aidev:demo-skill", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(sameRes.Status).To(Equal(skillpkg.StatusUnchanged))
		Expect(sameRes.Overwritten).To(BeFalse())

		// New version cleanly replaces old version and removes stale files.
		v2 := makeNormalized("demo-skill", "# v2", "new.txt")
		upRes, err := v2.Update(target, false, "aidev:demo-skill", "2.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(upRes.Status).To(Equal(skillpkg.StatusUpdated))
		Expect(upRes.Overwritten).To(BeTrue())
		Expect(filepath.Join(upRes.Path, "old.txt")).NotTo(BeAnExistingFile())
		Expect(filepath.Join(upRes.Path, "new.txt")).To(BeAnExistingFile())

		meta, err := skillpkg.ReadInstalled(target, "demo-skill")
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Source).To(Equal("aidev:demo-skill"))
		Expect(meta.Version).To(Equal("2.0.0"))
		Expect(meta.Hash).To(Equal(v2.Hash))
	})

	It("rejects local edits, source mismatches, untracked dirs, missing targets, and symlinks unless forced", func() {
		target := GinkgoT().TempDir()
		v1 := makeNormalized("demo-skill", "# v1", "note.txt")
		v2 := makeNormalized("demo-skill", "# v2", "note.txt")

		// Missing target returns os.ErrNotExist, empty source and closed package fail cleanly.
		_, err := v2.Update(target, false, "", "2.0.0")
		Expect(err).To(HaveOccurred())
		_, err = v2.Update(target, false, "aidev:demo-skill", "2.0.0")
		Expect(errors.Is(err, os.ErrNotExist)).To(BeTrue())
		closedPkg := makeNormalized("closed-skill", "# C", "")
		Expect(closedPkg.Close()).To(Succeed())
		_, err = closedPkg.Update(target, false, "aidev:closed-skill", "1.0.0")
		Expect(errors.Is(err, os.ErrClosed)).To(BeTrue())

		// Install v1, then test source mismatch.
		_, err = v1.Install(target, false, "aidev:demo-skill", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		_, err = v2.Update(target, false, "skillhub:demo-skill", "2.0.0")
		Expect(errors.Is(err, skillpkg.ErrSourceMismatch)).To(BeTrue())

		// Deleting SKILL.md on disk is also treated as local modification.
		Expect(os.Remove(filepath.Join(target, "demo-skill", "SKILL.md"))).To(Succeed())
		_, err = v2.Update(target, false, "aidev:demo-skill", "2.0.0")
		Expect(errors.Is(err, skillpkg.ErrLocallyModified)).To(BeTrue())
		Expect(os.WriteFile(filepath.Join(target, "demo-skill", "SKILL.md"), []byte("# v1"), 0o644)).To(Succeed())

		// Modify local file -> must reject without force and preserve edit.
		notePath := filepath.Join(target, "demo-skill", "note.txt")
		Expect(os.WriteFile(notePath, []byte("user edit"), 0o644)).To(Succeed())
		_, err = v2.Update(target, false, "aidev:demo-skill", "2.0.0")
		Expect(errors.Is(err, skillpkg.ErrLocallyModified)).To(BeTrue())
		Expect(os.ReadFile(notePath)).To(Equal([]byte("user edit")))

		// Force replaces local edits.
		forcedRes, err := v2.Update(target, true, "aidev:demo-skill", "2.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(forcedRes.Status).To(Equal(skillpkg.StatusUpdated))
		Expect(os.ReadFile(notePath)).To(Equal([]byte("extra")))

		// Untracked directory -> returns ErrNotTracked.
		untracked := filepath.Join(target, "untracked-skill")
		Expect(os.MkdirAll(untracked, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(untracked, "SKILL.md"), []byte("# Raw"), 0o644)).To(Succeed())
		uPkg := makeNormalized("untracked-skill", "# New", "")
		_, err = uPkg.Update(target, false, "aidev:untracked-skill", "1.0.0")
		Expect(errors.Is(err, skillpkg.ErrNotTracked)).To(BeTrue())

		// Symlink target rejected even with force.
		realDir := filepath.Join(GinkgoT().TempDir(), "real")
		Expect(os.MkdirAll(realDir, 0o755)).To(Succeed())
		Expect(os.Symlink(realDir, filepath.Join(target, "linked-skill"))).To(Succeed())
		lPkg := makeNormalized("linked-skill", "# Linked", "")
		_, err = lPkg.Update(target, true, "aidev:linked-skill", "1.0.0")
		Expect(errors.Is(err, skillpkg.ErrUnsafePath)).To(BeTrue())
	})

	It("lists tracked skills sorted by name, ignores untracked entries, and reports corrupt metadata", func() {
		missing := filepath.Join(GinkgoT().TempDir(), "does-not-exist")
		items, err := skillpkg.ListInstalled(missing)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(BeEmpty())

		target := GinkgoT().TempDir()
		_, err = makeNormalized("zeta", "# Z", "").Install(target, false, "aidev:zeta", "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		_, err = makeNormalized("alpha", "# A", "").Install(target, false, "skillhub:alpha", "1.2.0")
		Expect(err).NotTo(HaveOccurred())
		// Untracked directory, plain file, and hidden directory are skipped.
		Expect(os.MkdirAll(filepath.Join(target, "manual"), 0o755)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(target, ".staging"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(target, "README.md"), []byte("hi"), 0o644)).To(Succeed())

		items, err = skillpkg.ListInstalled(target)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(2))
		Expect(items[0].Name).To(Equal("alpha"))
		Expect(items[1].Name).To(Equal("zeta"))

		// ReadInstalled rejects invalid name and missing/untracked directories.
		_, err = skillpkg.ReadInstalled(target, "../bad")
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())
		_, err = skillpkg.ReadInstalled(target, "manual")
		Expect(errors.Is(err, skillpkg.ErrNotTracked)).To(BeTrue())
		_, err = skillpkg.ReadInstalled(target, "absent")
		Expect(errors.Is(err, os.ErrNotExist)).To(BeTrue())

		// Corrupt tracking metadata surfaces an error from ListInstalled.
		Expect(os.WriteFile(
			filepath.Join(target, "alpha", skillpkg.MetadataFilename),
			[]byte("{bad json"),
			0o644,
		)).To(Succeed())
		_, err = skillpkg.ListInstalled(target)
		Expect(errors.Is(err, skillpkg.ErrInvalidPackage)).To(BeTrue())
	})
})
