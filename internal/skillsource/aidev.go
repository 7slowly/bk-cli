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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/TencentBlueKing/bk-cli/internal/api"
	"github.com/TencentBlueKing/bk-cli/internal/config"
	"github.com/TencentBlueKing/bk-cli/internal/output"
	"github.com/TencentBlueKing/bk-cli/internal/requestexec"
	"github.com/TencentBlueKing/bk-cli/internal/skillpkg"
)

const (
	aidevGatewayName   = "bk-aidev"
	aidevSkillsPath    = "/openapi/aidev/private/v1/skills/"
	aidevPageSize      = 200
	maxAIDevListPages  = 20
	maxArchiveRedirect = 3
)

var (
	// ErrAIDevSkillNotFound indicates no accessible AIDev skill matched the exact skill_code.
	ErrAIDevSkillNotFound = errors.New("AIDev skill not found")
	// ErrAIDevSkillAmbiguous indicates multiple accessible spaces returned the same skill_code.
	ErrAIDevSkillAmbiguous = errors.New("multiple AIDev skills matched")
	// ErrUnsafeDownloadURL indicates a temporary download URL violated scheme or host constraints.
	ErrUnsafeDownloadURL = errors.New("unsafe download URL")
)

// AIDevSkillSummary describes one item returned by AIDev list_skills.
type AIDevSkillSummary struct {
	ID        int64  `json:"id"`
	SkillCode string `json:"skill_code"`
	Version   string `json:"version"`
	SpaceID   string `json:"space_id"`
}

// AIDevSkillPage describes a paginated response from AIDev list_skills.
type AIDevSkillPage struct {
	Page     int                 `json:"page"`
	NumPages int                 `json:"num_pages"`
	Count    int                 `json:"count"`
	Results  []AIDevSkillSummary `json:"results"`
}

// AIDevClient abstracts AIDev API requests needed to resolve a Skill and obtain its download URL.
// Replacing the two-hop API flow with a single-hop endpoint stays behind this seam.
type AIDevClient interface {
	ListSkills(ctx context.Context, spaceID, fuzzy string, page, pageSize int) (*AIDevSkillPage, error)
	GetSkillDownloadURL(ctx context.Context, skillID int64, spaceID string) (string, error)
}

// AIDevAPIError captures an HTTP or gateway failure returned by AIDev endpoints.
type AIDevAPIError struct {
	Status    int
	Message   string
	RequestID string
}

// Error formats the AIDev API failure with status and safe request ID when available.
func (e *AIDevAPIError) Error() string {
	parts := []string{e.Message}
	if e.Status > 0 && !strings.Contains(e.Message, strconv.Itoa(e.Status)) {
		parts[0] = fmt.Sprintf("HTTP %d: %s", e.Status, e.Message)
	}
	if e.RequestID != "" {
		parts = append(parts, "request_id: "+e.RequestID)
	}
	return strings.Join(parts, "; ")
}

// ArchiveDownloadOptions configures the credential-free archive download step.
type ArchiveDownloadOptions struct {
	Timeout            time.Duration
	AllowInsecureHTTP  bool
	InsecureSkipVerify bool
	MaxBytes           int64
}

// AIDevFetchOptions configures FetchAIDev resolution and archive retrieval.
type AIDevFetchOptions struct {
	Download ArchiveDownloadOptions
}

// AIDevArtifact holds a downloaded AIDev skill archive in a temporary file.
// Call Cleanup after installation or on error.
type AIDevArtifact struct {
	ZipPath   string
	SkillID   int64
	SkillCode string
	SpaceID   string
	Version   string
	Cleanup   func()
}

// GatewayAIDevClient implements AIDevClient through the shared bk-cli gateway runtime.
type GatewayAIDevClient struct {
	runtime *requestexec.Runtime
	stage   string
	headers []string
}

// NewGatewayAIDevClient constructs an AIDevClient backed by the shared requestexec runtime.
func NewGatewayAIDevClient(runtime *requestexec.Runtime, stage string, headers []string) *GatewayAIDevClient {
	return &GatewayAIDevClient{
		runtime: runtime,
		stage:   stage,
		headers: append([]string(nil), headers...),
	}
}

// PreviewAIDevListSpec builds the first-hop AIDev list_skills request spec used for dry-run previews.
func PreviewAIDevListSpec(spaceID, skillCode, stage string, headers []string) (requestexec.RequestSpec, error) {
	query := map[string]any{
		"fuzzy":     skillCode,
		"page":      1,
		"page_size": aidevPageSize,
	}
	if spaceID != "" {
		query["space_id"] = spaceID
	}
	rawParams, err := json.Marshal(query)
	if err != nil {
		return requestexec.RequestSpec{}, err
	}
	return requestexec.RequestSpec{
		GatewayName: aidevGatewayName,
		Method:      http.MethodGet,
		Path:        aidevSkillsPath,
		ParamsJSON:  string(rawParams),
		Stage:       stage,
		Headers:     headers,
		AuthConfig: &api.AuthRequirements{
			AppVerifiedRequired:  true,
			UserVerifiedRequired: true,
		},
	}, nil
}

// ListSkills queries AIDev private/v1/skills with fuzzy matching and pagination.
func (c *GatewayAIDevClient) ListSkills(
	_ context.Context,
	spaceID, fuzzy string,
	page, pageSize int,
) (*AIDevSkillPage, error) {
	query := map[string]any{
		"fuzzy":     fuzzy,
		"page":      page,
		"page_size": pageSize,
	}
	if spaceID != "" {
		query["space_id"] = spaceID
	}
	rawParams, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	result, err := requestexec.ExecuteRequest(c.runtime, requestexec.RequestSpec{
		GatewayName: aidevGatewayName,
		Method:      http.MethodGet,
		Path:        aidevSkillsPath,
		ParamsJSON:  string(rawParams),
		Stage:       c.stage,
		Headers:     c.headers,
		AuthConfig: &api.AuthRequirements{
			AppVerifiedRequired:  true,
			UserVerifiedRequired: true,
		},
	})
	if err != nil {
		return nil, err
	}
	payload, err := unwrapAIDevResponse(result.Envelope)
	if err != nil {
		return nil, err
	}
	var skillPage AIDevSkillPage
	if err := json.Unmarshal(payload, &skillPage); err != nil {
		return nil, fmt.Errorf("decode AIDev list_skills payload: %w", err)
	}
	return &skillPage, nil
}

// GetSkillDownloadURL requests a temporary archive download URL for the specified AIDev skill ID.
func (c *GatewayAIDevClient) GetSkillDownloadURL(_ context.Context, skillID int64, spaceID string) (string, error) {
	var paramsJSON string
	if spaceID != "" {
		rawParams, err := json.Marshal(map[string]any{"space_id": spaceID})
		if err != nil {
			return "", err
		}
		paramsJSON = string(rawParams)
	}
	result, err := requestexec.ExecuteRequest(c.runtime, requestexec.RequestSpec{
		GatewayName: aidevGatewayName,
		Method:      http.MethodGet,
		Path:        fmt.Sprintf("%s%d/download/", aidevSkillsPath, skillID),
		ParamsJSON:  paramsJSON,
		Stage:       c.stage,
		Headers:     c.headers,
		AuthConfig: &api.AuthRequirements{
			AppVerifiedRequired:  true,
			UserVerifiedRequired: true,
		},
	})
	if err != nil {
		return "", err
	}
	payload, err := unwrapAIDevResponse(result.Envelope)
	if err != nil {
		return "", err
	}
	var body struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return "", fmt.Errorf("decode AIDev download payload: %w", err)
	}
	if strings.TrimSpace(body.URL) == "" {
		return "", errors.New("AIDev download endpoint returned an empty URL")
	}
	return body.URL, nil
}

// FetchAIDev locates an AIDev skill by exact skill_code, requests its temporary
// download URL, and downloads the archive using a credential-free HTTP client.
func FetchAIDev(
	ctx context.Context,
	client AIDevClient,
	source Source,
	opts AIDevFetchOptions,
) (*AIDevArtifact, error) {
	if client == nil {
		return nil, errors.New("AIDev client is required")
	}
	if source.Kind != KindAIDev || source.Location == "" {
		return nil, errors.New("FetchAIDev requires an aidev source")
	}
	matched, err := resolveAIDevSkill(ctx, client, source.SpaceID, source.Location)
	if err != nil {
		return nil, err
	}
	downloadURL, err := client.GetSkillDownloadURL(ctx, matched.ID, matched.SpaceID)
	if err != nil {
		return nil, err
	}
	zipPath, cleanup, err := DownloadArchive(ctx, downloadURL, opts.Download)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(matched.Version)
	if version == "" {
		version = "latest"
	}
	return &AIDevArtifact{
		ZipPath:   zipPath,
		SkillID:   matched.ID,
		SkillCode: matched.SkillCode,
		SpaceID:   matched.SpaceID,
		Version:   version,
		Cleanup:   cleanup,
	}, nil
}

func resolveAIDevSkill(ctx context.Context, client AIDevClient, spaceID, skillCode string) (AIDevSkillSummary, error) {
	var matches []AIDevSkillSummary
	for page := 1; page <= maxAIDevListPages; page++ {
		resp, err := client.ListSkills(ctx, spaceID, skillCode, page, aidevPageSize)
		if err != nil {
			return AIDevSkillSummary{}, err
		}
		if resp == nil {
			break
		}
		for _, item := range resp.Results {
			if item.SkillCode != skillCode {
				continue
			}
			if spaceID != "" && item.SpaceID != spaceID {
				continue
			}
			matches = append(matches, item)
		}
		if resp.NumPages <= page || len(resp.Results) == 0 {
			break
		}
	}
	if len(matches) == 0 {
		return AIDevSkillSummary{}, fmt.Errorf("%w: %s", ErrAIDevSkillNotFound, skillCode)
	}
	if len(matches) > 1 {
		spaces := make([]string, 0, len(matches))
		for _, m := range matches {
			if m.SpaceID != "" {
				spaces = append(spaces, m.SpaceID)
			}
		}
		return AIDevSkillSummary{}, fmt.Errorf(
			"%w for %q (spaces: %s); specify aidev:<space_id>/%s",
			ErrAIDevSkillAmbiguous,
			skillCode,
			strings.Join(spaces, ", "),
			skillCode,
		)
	}
	return matches[0], nil
}

// DownloadArchive fetches a skill zip archive from rawURL without sending BlueKing
// gateway credentials. It enforces HTTPS (unless AllowInsecureHTTP is enabled),
// same-host non-downgrading redirects, and a hard download byte ceiling.
func DownloadArchive(ctx context.Context, rawURL string, opts ArchiveDownloadOptions) (string, func(), error) {
	parsed, err := validateDownloadURL(rawURL, opts.AllowInsecureHTTP)
	if err != nil {
		return "", nil, err
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = skillpkg.MaxDownloadSize
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = config.DefaultTimeout
	}
	client := api.NewClient(timeout, api.WithInsecureSkipVerify(opts.InsecureSkipVerify)).HTTPClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxArchiveRedirect {
			return fmt.Errorf("%w: exceeded %d redirects", ErrUnsafeDownloadURL, maxArchiveRedirect)
		}
		prev := via[len(via)-1].URL
		if !strings.EqualFold(req.URL.Host, parsed.Host) {
			return fmt.Errorf("%w: cross-host redirect to %q is forbidden", ErrUnsafeDownloadURL, req.URL.Host)
		}
		if prev.Scheme == "https" && req.URL.Scheme != "https" {
			return fmt.Errorf("%w: redirect downgraded scheme to %q", ErrUnsafeDownloadURL, req.URL.Scheme)
		}
		if req.URL.Scheme != "https" && (!opts.AllowInsecureHTTP || req.URL.Scheme != "http") {
			return fmt.Errorf("%w: unsupported redirect scheme %q", ErrUnsafeDownloadURL, req.URL.Scheme)
		}
		stripSensitiveHeaders(req.Header)
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", nil, fmt.Errorf("build archive request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("download archive: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("download archive failed with HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return "", nil, fmt.Errorf("archive exceeds %d bytes", maxBytes)
	}

	tempParent, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", nil, fmt.Errorf("resolve temp directory: %w", err)
	}
	tempFile, err := os.CreateTemp(tempParent, "bk-cli-aidev-skill-*.zip")
	if err != nil {
		return "", nil, fmt.Errorf("create temp archive: %w", err)
	}
	tempPath := tempFile.Name()
	cleanup := func() { _ = os.Remove(tempPath) }

	written, copyErr := io.Copy(tempFile, io.LimitReader(resp.Body, maxBytes+1))
	closeErr := tempFile.Close()
	if copyErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("read archive body: %w", copyErr)
	}
	if closeErr != nil {
		cleanup()
		return "", nil, fmt.Errorf("close temp archive: %w", closeErr)
	}
	if written > maxBytes {
		cleanup()
		return "", nil, fmt.Errorf("archive exceeds %d bytes", maxBytes)
	}
	return tempPath, cleanup, nil
}

func validateDownloadURL(rawURL string, allowInsecureHTTP bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n") {
		return nil, fmt.Errorf("%w: empty or malformed URL", ErrUnsafeDownloadURL)
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return nil, fmt.Errorf("%w: invalid download URL", ErrUnsafeDownloadURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: embedded credentials are forbidden", ErrUnsafeDownloadURL)
	}
	switch u.Scheme {
	case "https":
		return u, nil
	case "http":
		if allowInsecureHTTP {
			return u, nil
		}
		return nil, fmt.Errorf("%w: HTTP download URL requires --insecure", ErrUnsafeDownloadURL)
	default:
		return nil, fmt.Errorf("%w: unsupported scheme %q", ErrUnsafeDownloadURL, u.Scheme)
	}
}

func stripSensitiveHeaders(headers http.Header) {
	for _, key := range []string{"Authorization", "X-Bkapi-Authorization", "X-Bk-Tenant-Id", "Cookie"} {
		headers.Del(key)
	}
}

func unwrapAIDevResponse(env *output.Envelope) (json.RawMessage, error) {
	if env == nil {
		return nil, errors.New("AIDev request returned an empty envelope")
	}
	reqID := safeRequestID(env.Headers)
	if !env.OK || (env.Status != 0 && env.Status != http.StatusOK) {
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = extractEnvelopeMessage(env.Data)
		}
		if msg == "" {
			msg = "AIDev API request failed"
		}
		return nil, &AIDevAPIError{Status: env.Status, Message: msg, RequestID: reqID}
	}
	raw, err := json.Marshal(env.Data)
	if err != nil {
		return nil, fmt.Errorf("encode AIDev response data: %w", err)
	}
	var wrapper struct {
		Result  *bool           `json:"result"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapper); err == nil {
		if wrapper.Result != nil && !*wrapper.Result {
			msg := strings.TrimSpace(wrapper.Message)
			if msg == "" {
				msg = "AIDev API returned result=false"
			}
			return nil, &AIDevAPIError{Status: env.Status, Message: msg, RequestID: reqID}
		}
		if len(wrapper.Data) > 0 && string(wrapper.Data) != "null" {
			return wrapper.Data, nil
		}
	}
	return raw, nil
}

func extractEnvelopeMessage(data any) string {
	obj, ok := data.(map[string]any)
	if !ok {
		return ""
	}
	for _, key := range []string{"message", "error_message", "detail"} {
		if val, ok := obj[key].(string); ok && strings.TrimSpace(val) != "" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func safeRequestID(headers map[string]string) string {
	for _, key := range []string{"X-Bkapi-Request-Id", "X-Request-Id"} {
		for k, v := range headers {
			if strings.EqualFold(k, key) && v != "" && len(v) <= 256 &&
				strings.IndexFunc(v, unicode.IsControl) < 0 {
				return v
			}
		}
	}
	return ""
}
