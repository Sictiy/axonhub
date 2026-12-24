package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/scopes"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/aisdk"
)

const fingerprintSamples = 3

type playgroundFingerprintBank struct {
	mu       sync.Mutex
	detector playgroundFingerprintDetector
}

func (b *playgroundFingerprintBank) load(ctx context.Context) (playgroundFingerprintDetector, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.detector != nil {
		return b.detector, nil
	}

	dir := strings.TrimSpace(os.Getenv("AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR"))
	if dir == "" {
		return nil, errors.New("fingerprint reference bank is not configured")
	}
	// An absolute filesystem path cannot be interpreted as a detector download URL.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	detector, err := lmfpd.Load(ctx, lmfpd.LoadOptions{Sources: []string{dir}})
	if err != nil {
		return nil, err
	}
	b.detector = detector
	return detector, nil
}

type playgroundFingerprintResult struct {
	Decision       string                 `json:"decision"`
	Candidates     []lmfpd.AnalysisResult `json:"candidates"`
	Probability    *float64               `json:"probability"`
	UsedSamples    int                    `json:"used_samples"`
	FailedSamples  int                    `json:"failed_samples"`
	BankBuiltAt    string                 `json:"bank_built_at"`
	RequestedModel string                 `json:"requested_model"`
	RoutedModel    string                 `json:"routed_model,omitempty"`
	TestedAt       string                 `json:"tested_at"`
}

func (h *PlaygroundHandlers) ModelFingerprint(c *gin.Context) {
	cancel := middleware.SelectLLMTimeout(c, true)
	defer cancel()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Minute)
	defer cancel()

	var input struct {
		ChannelID string `json:"channel_id"`
		Model     string `json:"model"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	if err := c.ShouldBindJSON(&input); err != nil {
		JSONError(c, http.StatusBadRequest, errors.New("invalid fingerprint request"))
		return
	}
	channelID, err := objects.ParseGUID(input.ChannelID)
	if err != nil || channelID.Type != ent.TypeChannel || channelID.ID <= 0 || strings.TrimSpace(input.Model) == "" {
		JSONError(c, http.StatusBadRequest, errors.New("a valid channel and model are required"))
		return
	}

	projectID, hasProject := contexts.GetProjectID(ctx)
	user, _ := contexts.GetUser(ctx)
	if !hasProject || projectID <= 0 || !fingerprintProjectAccess(user, projectID) ||
		!authz.HasScope(ctx, scopes.ScopeReadChannels) || !authz.HasScope(ctx, scopes.ScopeWriteRequests) {
		JSONError(c, http.StatusForbidden, errors.New("project access and read_channels and write_requests permissions are required"))
		return
	}
	project, err := h.ProjectService.GetProjectByID(ctx, projectID)
	if err != nil {
		JSONError(c, http.StatusForbidden, errors.New("project is not available"))
		return
	}

	specified := orchestrator.NewSpecifiedChannelSelector(h.ChannelService, channelID)
	specified.EnabledOnly = true
	var selector orchestrator.CandidateSelector = specified
	if profile := project.GetActiveProfile(); profile != nil {
		selector = orchestrator.WithSelectedChannelsSelector(selector, profile.ChannelIDs)
		if len(profile.ChannelTags) > 0 {
			selector = orchestrator.WithChannelTagsFilterSelector(selector, profile.ChannelTags, profile.ChannelTagsMatchMode)
		}
	}
	processor := h.ChatCompletionOrchestrator.WithChannelSelector(selector)

	bank, err := h.fingerprint.load(ctx)
	if err != nil {
		log.Warn(ctx, "Playground fingerprint reference bank unavailable", log.Cause(err))
		JSONError(c, http.StatusServiceUnavailable, errors.New("fingerprint reference bank is unavailable"))
		return
	}
	challenges, err := lmfpd.GenerateChallenges(fingerprintSamples)
	if err != nil {
		JSONError(c, http.StatusInternalServerError, errors.New("could not generate fingerprint samples"))
		return
	}

	result, err := runPlaygroundFingerprint(ctx, input.Model, channelID.ID, bank, challenges, processor.Process)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, context.DeadlineExceeded) {
			status = http.StatusGatewayTimeout
		}
		JSONError(c, status, err)
		return
	}
	result.TestedAt = time.Now().UTC().Format(time.RFC3339)
	c.JSON(http.StatusOK, result)
}

func fingerprintProjectAccess(user *ent.User, projectID int) bool {
	if user == nil {
		return false
	}
	return user.IsOwner || slices.ContainsFunc(user.Edges.ProjectUsers, func(member *ent.UserProject) bool {
		return member.ProjectID == projectID
	})
}

type playgroundFingerprintDetector interface {
	Analyze([]lmfpd.Output, bool) (*lmfpd.Analysis, error)
	BuiltAt() string
}

func runPlaygroundFingerprint(
	ctx context.Context,
	model string,
	channelID int,
	bank playgroundFingerprintDetector,
	challenges []lmfpd.Challenge,
	process func(context.Context, *httpclient.Request) (orchestrator.ChatCompletionResult, error),
) (playgroundFingerprintResult, error) {
	result := playgroundFingerprintResult{RequestedModel: model, BankBuiltAt: bank.BuiltAt()}
	type sampleResult struct {
		text          string
		expectedCount int
		route        orchestrator.ResponseRoute
		err          error
	}
	samples := make([]sampleResult, len(challenges))
	var wg sync.WaitGroup
	for i, challenge := range challenges {
		wg.Add(1)
		go func(i int, challenge lmfpd.Challenge) {
			defer wg.Done()
			if err := ctx.Err(); err != nil {
				samples[i].err = err
				return
			}
			body, err := json.Marshal(aisdk.Request{
				Model:     model,
				MaxTokens: lo.ToPtr(int64(8192)),
				Messages: []aisdk.UIMessage{{
					Role:  "user",
					Parts: []aisdk.UIMessagePart{{Type: "text", Text: challenge.Prompt}},
				}},
			})
			if err != nil {
				samples[i].err = err
				return
			}
			resp, err := process(ctx, &httpclient.Request{
				Method: http.MethodPost, Path: "/admin/playground/fingerprint",
				ContentType: "application/json", Body: body,
				Headers: http.Header{"Content-Type": []string{"application/json"}},
			})
			if err != nil {
				samples[i].err = err
				return
			}
			text, err := collectFingerprintText(ctx, resp.ChatCompletionStream)
			if err != nil {
				samples[i].err = err
				return
			}
			samples[i] = sampleResult{text: text, expectedCount: challenge.ExpectedCount, route: resp.Route}
		}(i, challenge)
	}
	wg.Wait()

	outputs := make([]lmfpd.Output, 0, len(challenges))
	var route orchestrator.ResponseRoute
	for _, sample := range samples {
		if sample.err != nil || sample.route.ChannelID != channelID ||
			(len(outputs) > 0 && sample.route != route) {
			result.FailedSamples++
			continue
		}
		route = sample.route
		outputs = append(outputs, lmfpd.Output{Text: sample.text, ExpectedCount: sample.expectedCount})
	}

	if err := ctx.Err(); err != nil {
		return result, err
	}
	if len(outputs) == 0 {
		result.Decision = "unscorable"
		return result, nil
	}
	score, err := bank.Analyze(outputs, false)
	if err != nil {
		return result, errors.New("could not score fingerprint samples")
	}
	result.Decision = score.Decision
	result.Candidates = score.Results[:min(3, len(score.Results))]
	result.Probability = score.Probability
	result.UsedSamples = score.UsedOutputs
	result.RoutedModel = route.Model
	return result, nil
}

func collectFingerprintText(ctx context.Context, stream streams.Stream[*httpclient.StreamEvent]) (string, error) {
	if stream == nil {
		return "", errors.New("missing fingerprint sample stream")
	}
	defer func() {
		_ = stream.Close()
		if waiter, ok := stream.(streams.FinalizationWaiter); ok {
			waiter.WaitForFinalization()
		}
	}()

	var text strings.Builder
	var terminal, failed bool
	for stream.Next() {
		event := stream.Current()
		if event == nil {
			continue
		}
		if string(event.Data) == "[DONE]" {
			terminal = true
			continue
		}
		var chunk struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(event.Data, &chunk); err != nil {
			failed = true
			continue
		}
		switch chunk.Type {
		case "finish":
			terminal = true
		case "error", "abort":
			failed = true
		case "text-delta":
			if text.Len()+len(chunk.Delta) > 128<<10 {
				failed = true
			}
			if !failed {
				text.WriteString(chunk.Delta)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := stream.Err(); err != nil {
		return "", err
	}
	if !terminal || failed {
		return "", errors.New("fingerprint sample did not complete")
	}
	acknowledgeStreamDelivery(ctx, stream)
	if text.Len() == 0 {
		return "", errors.New("fingerprint sample contained no assistant text")
	}
	return text.String(), nil
}
