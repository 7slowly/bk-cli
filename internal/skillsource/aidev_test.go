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

package skillsource

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/TencentBlueKing/bk-cli/internal/config"
	"github.com/TencentBlueKing/bk-cli/internal/credential"
	"github.com/TencentBlueKing/bk-cli/internal/requestexec"
)

type fakeAIDevClient struct {
	pages       map[int]*AIDevSkillPage
	downloadURL string
	listErr     error
	downloadErr error
}

func (f *fakeAIDevClient) ListSkills(
	_ context.Context,
	_, _ string,
	page, _ int,
) (*AIDevSkillPage, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.pages[page], nil
}

func (f *fakeAIDevClient) GetSkillDownloadURL(_ context.Context, _ int64, _ string) (string, error) {
	if f.downloadErr != nil {
		return "", f.downloadErr
	}
	return f.downloadURL, nil
}

var _ = Describe("AIDev skill source", func() {
	It("parses aidev sources and round-trips StableIDs", func() {
		src, err := Parse("aidev:my-skill_1", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(src).To(Equal(Source{
			Kind:     KindAIDev,
			Location: "my-skill_1",
			StableID: "aidev:my-skill_1",
		}))

		scoped, err := Parse("aidev:space-alpha/my-skill_1", "")
		Expect(err).NotTo(HaveOccurred())
		Expect(scoped).To(Equal(Source{
			Kind:     KindAIDev,
			Location: "my-skill_1",
			SpaceID:  "space-alpha",
			StableID: "aidev:my-skill_1",
		}))

		for _, bad := range []string{
			"aidev:",
			"aidev:/skill",
			"aidev:space/",
			"aidev:a/b/c",
			"aidev:../escape",
			"aidev:bad..code",
			"aidev:space/bad..code",
			"aidev:space\\code",
			"aidev:" + strings.Repeat("a", 65),
		} {
			_, err = Parse(bad, "")
			Expect(err).To(HaveOccurred(), bad)
		}
		_, err = Parse("aidev:my-skill", "main")
		Expect(err).To(HaveOccurred())

		// Round-trip StableID parsing across all tracked source kinds.
		for _, tc := range []struct {
			stableID string
			kind     string
		}{
			{"aidev:my-skill", KindAIDev},
			{"skillhub:p_demo", KindHub},
			{"github:owner/repo", KindGitHub},
			{"local:" + filepath.Join(sourceTestDir(), "demo"), KindLocal},
			{"local:" + filepath.Join(sourceTestDir(), "demo.zip"), KindZIP},
		} {
			parsed, parseErr := ParseStableID(tc.stableID)
			Expect(parseErr).NotTo(HaveOccurred(), tc.stableID)
			Expect(parsed.Kind).To(Equal(tc.kind))
		}
		_, err = ParseStableID("local:relative/path")
		Expect(err).To(HaveOccurred())
		_, err = ParseStableID("unknown:abc")
		Expect(err).To(HaveOccurred())
	})

	It("resolves exact skill_code across pages and handles missing/ambiguous matches", func() {
		archiveServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(BeEmpty())
			Expect(r.Header.Get("X-Bkapi-Authorization")).To(BeEmpty())
			_, _ = w.Write([]byte("zip-bytes"))
		}))
		DeferCleanup(archiveServer.Close)

		client := &fakeAIDevClient{
			pages: map[int]*AIDevSkillPage{
				1: {
					Page:     1,
					NumPages: 2,
					Results: []AIDevSkillSummary{
						{ID: 10, SkillCode: "demo-extra", Version: "1.0.0", SpaceID: "s1"},
					},
				},
				2: {
					Page:     2,
					NumPages: 2,
					Results: []AIDevSkillSummary{
						{ID: 42, SkillCode: "demo", Version: "2.3.0", SpaceID: "s2"},
					},
				},
			},
			downloadURL: archiveServer.URL + "/skill.zip",
		}
		src, err := Parse("aidev:demo", "")
		Expect(err).NotTo(HaveOccurred())
		artifact, err := FetchAIDev(context.Background(), client, src, AIDevFetchOptions{
			Download: ArchiveDownloadOptions{InsecureSkipVerify: true},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(artifact.Cleanup)
		Expect(artifact.SkillID).To(Equal(int64(42)))
		Expect(artifact.Version).To(Equal("2.3.0"))
		Expect(artifact.SpaceID).To(Equal("s2"))
		Expect(os.ReadFile(artifact.ZipPath)).To(Equal([]byte("zip-bytes")))

		// Missing skill returns ErrAIDevSkillNotFound.
		missingSrc, err := Parse("aidev:absent", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = FetchAIDev(context.Background(), client, missingSrc, AIDevFetchOptions{})
		Expect(errors.Is(err, ErrAIDevSkillNotFound)).To(BeTrue())

		// Ambiguous matches across spaces return ErrAIDevSkillAmbiguous.
		ambigClient := &fakeAIDevClient{
			pages: map[int]*AIDevSkillPage{
				1: {
					Page:     1,
					NumPages: 1,
					Results: []AIDevSkillSummary{
						{ID: 1, SkillCode: "dup", Version: "1.0.0", SpaceID: "s1"},
						{ID: 2, SkillCode: "dup", Version: "1.0.0", SpaceID: "s2"},
					},
				},
			},
		}
		dupSrc, err := Parse("aidev:dup", "")
		Expect(err).NotTo(HaveOccurred())
		_, err = FetchAIDev(context.Background(), ambigClient, dupSrc, AIDevFetchOptions{})
		Expect(errors.Is(err, ErrAIDevSkillAmbiguous)).To(BeTrue())

		// Nil client or wrong source kind fails cleanly.
		_, err = FetchAIDev(context.Background(), nil, src, AIDevFetchOptions{})
		Expect(err).To(HaveOccurred())
		_, err = FetchAIDev(context.Background(), client, Source{Kind: KindHub, Location: "p_x"}, AIDevFetchOptions{})
		Expect(err).To(HaveOccurred())
	})

	It("enforces download URL security, redirect policies, and size limits", func() {
		// Reject unsafe schemes, empty URLs, and embedded credentials.
		for _, badURL := range []string{
			"",
			"ftp://example.com/a.zip",
			"http://example.com/a.zip",
			"https://user:pass@example.com/a.zip",
			"https://example.com/\nline",
		} {
			_, _, err := DownloadArchive(context.Background(), badURL, ArchiveDownloadOptions{})
			Expect(errors.Is(err, ErrUnsafeDownloadURL)).To(BeTrue(), badURL)
		}

		// Cross-host redirect is forbidden.
		otherHost := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("other"))
		}))
		DeferCleanup(otherHost.Close)

		var redirectMode string
		primary := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cross":
				http.Redirect(w, r, otherHost.URL+"/file.zip", http.StatusFound)
			case "/downgrade":
				http.Redirect(w, r, "http://"+r.Host+"/final", http.StatusFound)
			case "/same":
				http.Redirect(w, r, "/final", http.StatusFound)
			case "/loop":
				http.Redirect(w, r, "/loop", http.StatusFound)
			case "/final":
				Expect(r.Header.Get("Authorization")).To(BeEmpty())
				_, _ = w.Write([]byte("ok-body"))
			case "/big":
				_, _ = w.Write([]byte(strings.Repeat("x", 64)))
			case "/err":
				w.WriteHeader(http.StatusForbidden)
			default:
				_ = redirectMode
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(primary.Close)

		opts := ArchiveDownloadOptions{
			InsecureSkipVerify: true,
			Timeout:            5 * time.Second,
			MaxBytes:           32,
		}
		_, _, err := DownloadArchive(context.Background(), primary.URL+"/cross", opts)
		Expect(errors.Is(err, ErrUnsafeDownloadURL)).To(BeTrue())

		_, _, err = DownloadArchive(context.Background(), primary.URL+"/downgrade", opts)
		Expect(errors.Is(err, ErrUnsafeDownloadURL)).To(BeTrue())

		_, _, err = DownloadArchive(context.Background(), primary.URL+"/loop", opts)
		Expect(errors.Is(err, ErrUnsafeDownloadURL)).To(BeTrue())

		_, _, err = DownloadArchive(context.Background(), primary.URL+"/big", opts)
		Expect(err).To(HaveOccurred())

		_, _, err = DownloadArchive(context.Background(), primary.URL+"/err", opts)
		Expect(err).To(HaveOccurred())

		// Same-host HTTPS redirect succeeds.
		path, cleanup, err := DownloadArchive(context.Background(), primary.URL+"/same", opts)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cleanup)
		Expect(os.ReadFile(path)).To(Equal([]byte("ok-body")))

		// Plain HTTP works only when AllowInsecureHTTP is true.
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("plain"))
		}))
		DeferCleanup(plain.Close)
		p2, c2, err := DownloadArchive(context.Background(), plain.URL, ArchiveDownloadOptions{AllowInsecureHTTP: true})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c2)
		Expect(os.ReadFile(p2)).To(Equal([]byte("plain")))
	})

	It("executes two-hop gateway requests via GatewayAIDevClient and surfaces structured API errors", func() {
		archiveServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("X-Bkapi-Authorization")).To(BeEmpty())
			Expect(r.Header.Get("Authorization")).To(BeEmpty())
			_, _ = w.Write([]byte("archive-data"))
		}))
		DeferCleanup(archiveServer.Close)

		mode := "ok"
		gwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			Expect(r.Header.Get("Authorization")).To(Equal("Bearer personal-tok"))
			w.Header().Set("X-Bkapi-Request-Id", "req-99")
			switch {
			case mode == "http_error":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"forbidden space"}`))
			case mode == "result_false":
				_, _ = w.Write([]byte(`{"result":false,"message":"skill archived"}`))
			case mode == "empty_url" && strings.HasSuffix(r.URL.Path, "/download/"):
				_, _ = w.Write([]byte(`{"result":true,"data":{"url":""}}`))
			case r.URL.Path == "/bk-aidev/prod/openapi/aidev/private/v1/skills/":
				Expect(r.URL.Query().Get("fuzzy")).To(Equal("code-1"))
				Expect(r.URL.Query().Get("space_id")).To(Equal("sp-1"))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data": map[string]any{
						"page":      1,
						"num_pages": 1,
						"count":     1,
						"results": []map[string]any{
							{"id": 7, "skill_code": "code-1", "version": "", "space_id": "sp-1"},
						},
					},
				})
			case r.URL.Path == "/bk-aidev/prod/openapi/aidev/private/v1/skills/7/download/":
				Expect(r.URL.Query().Get("space_id")).To(Equal("sp-1"))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": true,
					"data":   map[string]any{"url": archiveServer.URL + "/a.zip", "download_count": 3},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		DeferCleanup(gwServer.Close)

		rt := &requestexec.Runtime{
			ContextName: "test",
			Config: &config.Config{
				BkAPIURLTmpl: gwServer.URL + "/{gateway_name}",
			},
			Credential: &credential.Credential{
				Type:          credential.TypePersonalToken,
				PersonalToken: "personal-tok",
			},
		}
		client := NewGatewayAIDevClient(rt, "prod", nil)
		src, err := Parse("aidev:sp-1/code-1", "")
		Expect(err).NotTo(HaveOccurred())

		artifact, err := FetchAIDev(context.Background(), client, src, AIDevFetchOptions{
			Download: ArchiveDownloadOptions{AllowInsecureHTTP: true},
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(artifact.Cleanup)
		Expect(artifact.Version).To(Equal("latest"))
		Expect(os.ReadFile(artifact.ZipPath)).To(Equal([]byte("archive-data")))

		// Preview spec mirrors the first-hop query and auth contract.
		spec, err := PreviewAIDevListSpec("sp-1", "code-1", "prod", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.GatewayName).To(Equal("bk-aidev"))
		Expect(spec.Path).To(Equal("/openapi/aidev/private/v1/skills/"))
		Expect(spec.AuthConfig.RequiresAppVerification()).To(BeTrue())
		Expect(spec.AuthConfig.RequiresUserVerification()).To(BeTrue())

		// Error modes surface structured AIDevAPIError with request ID.
		mode = "http_error"
		_, err = client.ListSkills(context.Background(), "sp-1", "code-1", 1, 200)
		var apiErr *AIDevAPIError
		Expect(errors.As(err, &apiErr)).To(BeTrue())
		Expect(apiErr.Status).To(Equal(http.StatusForbidden))
		Expect(apiErr.Error()).To(ContainSubstring("req-99"))
		Expect(apiErr.Error()).To(ContainSubstring("forbidden space"))

		mode = "result_false"
		_, err = client.ListSkills(context.Background(), "sp-1", "code-1", 1, 200)
		Expect(errors.As(err, &apiErr)).To(BeTrue())
		Expect(apiErr.Error()).To(ContainSubstring("skill archived"))

		mode = "empty_url"
		_, err = client.GetSkillDownloadURL(context.Background(), 7, "sp-1")
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("empty URL"))

		// Unwrapped payload, error propagation, and Content-Length overflow paths.
		_, err = unwrapAIDevResponse(nil)
		Expect(err).To(HaveOccurred())
		Expect(extractEnvelopeMessage("not-a-map")).To(BeEmpty())
		Expect(extractEnvelopeMessage(map[string]any{"other": 1})).To(BeEmpty())
		Expect(safeRequestID(map[string]string{"X-Request-Id": "bad\nval"})).To(BeEmpty())

		listErrClient := &fakeAIDevClient{listErr: errors.New("boom-list")}
		_, err = FetchAIDev(context.Background(), listErrClient, src, AIDevFetchOptions{})
		Expect(err).To(MatchError("boom-list"))

		dlErrClient := &fakeAIDevClient{
			pages: map[int]*AIDevSkillPage{
				1: {Page: 1, NumPages: 1, Results: []AIDevSkillSummary{{ID: 1, SkillCode: "code-1", SpaceID: "sp-1"}}},
			},
			downloadErr: errors.New("boom-dl"),
		}
		_, err = FetchAIDev(context.Background(), dlErrClient, src, AIDevFetchOptions{})
		Expect(err).To(MatchError("boom-dl"))

		// Unwrapped payload without {"data": ...} decodes directly.
		bareServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/bk-aidev/prod/openapi/aidev/private/v1/skills/":
				_, _ = w.Write([]byte(
					`{"page":1,"num_pages":1,"count":1,` +
						`"results":[{"id":9,"skill_code":"bare","version":"1.0.0","space_id":"sp-x"}]}`,
				))
			default:
				_, _ = w.Write([]byte(`{"url":"not-valid"}`))
			}
		}))
		DeferCleanup(bareServer.Close)
		bareRT := &requestexec.Runtime{
			ContextName: "test",
			Config:      &config.Config{BkAPIURLTmpl: bareServer.URL + "/{gateway_name}"},
			Credential:  &credential.Credential{Type: credential.TypePersonalToken, PersonalToken: "tok"},
		}
		bareClient := NewGatewayAIDevClient(bareRT, "prod", nil)
		page, err := bareClient.ListSkills(context.Background(), "", "bare", 1, 200)
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Results).To(HaveLen(1))
		Expect(page.Results[0].ID).To(Equal(int64(9)))

		// Content-Length exceeding maxBytes fails before body copy.
		clServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(clServer.Close)
		_, _, err = DownloadArchive(context.Background(), clServer.URL, ArchiveDownloadOptions{
			AllowInsecureHTTP: true,
			MaxBytes:          10,
		})
		Expect(err).To(HaveOccurred())
	})
})
