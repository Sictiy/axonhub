package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/ent"
	"github.com/looplj/axonhub/internal/ent/channel"
	"github.com/looplj/axonhub/internal/ent/datastorage"
	"github.com/looplj/axonhub/internal/ent/enttest"
	"github.com/looplj/axonhub/internal/ent/project"
	"github.com/looplj/axonhub/internal/ent/request"
	"github.com/looplj/axonhub/internal/objects"
	"github.com/looplj/axonhub/internal/pkg/xcache"
	"github.com/looplj/axonhub/internal/server/biz"
	"github.com/looplj/axonhub/internal/server/middleware"
	"github.com/looplj/axonhub/internal/server/orchestrator"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer/aisdk"
)

type testFingerprintDetector struct {
	analyze func([]lmfpd.Output, bool) (*lmfpd.Analysis, error)
}

func (d testFingerprintDetector) Analyze(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
	return d.analyze(outputs, strict)
}

func (testFingerprintDetector) BuiltAt() string { return "fixture-bank" }

func TestPlaygroundFingerprintPartialAndRouteMismatch(t *testing.T) {
	var calls int
	detector := testFingerprintDetector{func(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
		require.False(t, strict)
		require.Equal(t, []lmfpd.Output{{Text: "1, 2, 3", ExpectedCount: 301}}, outputs)
		return &lmfpd.Analysis{Decision: "partial", UsedOutputs: 1, Results: []lmfpd.AnalysisResult{{Model: "fixture"}}}, nil
	}}
	challenges := []lmfpd.Challenge{
		{Prompt: "question 1", ExpectedCount: 301},
		{Prompt: "question 2", ExpectedCount: 302},
		{Prompt: "question 3", ExpectedCount: 303},
	}
	process := func(ctx context.Context, r *httpclient.Request) (orchestrator.ChatCompletionResult, error) {
		var req aisdk.Request
		require.NoError(t, json.Unmarshal(r.Body, &req))
		require.Equal(t, "alias", req.Model)
		require.Empty(t, req.System)
		require.Empty(t, req.Tools)
		require.Len(t, req.Messages, 1)
		require.Equal(t, challenges[calls].Prompt, req.Messages[0].Parts[0].Text)
		calls++
		if calls == 2 {
			return orchestrator.ChatCompletionResult{}, errors.New("sample failed")
		}
		channelID := 7
		if calls == 3 {
			channelID = 8
		}
		return orchestrator.ChatCompletionResult{
			Route: orchestrator.ResponseRoute{ChannelID: channelID, Model: "wire-model"},
			ChatCompletionStream: streams.SliceStream([]*httpclient.StreamEvent{
				{Data: []byte(`{"type":"reasoning-delta","delta":"ignore these 9s"}`)},
				{Data: []byte(`{"type":"text-delta","delta":"1, "}`)},
				{Data: []byte(`{"type":"text-delta","delta":"2, 3"}`)},
				{Data: []byte("[DONE]")},
			}),
		}, nil
	}

	result, err := runPlaygroundFingerprint(t.Context(), "alias", 7, detector, challenges, process)
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	require.Equal(t, "partial", result.Decision)
	require.Equal(t, 2, result.FailedSamples)
	require.Equal(t, 1, result.UsedSamples)
	require.Nil(t, result.Probability)
	require.Equal(t, "wire-model", result.RoutedModel)
	require.Equal(t, "fixture-bank", result.BankBuiltAt)
}

func TestPlaygroundFingerprintRejectsInterruptedStream(t *testing.T) {
	text := &httpclient.StreamEvent{Data: []byte(`{"type":"text-delta","delta":"1, 2"}`)}
	_, err := collectFingerprintText(t.Context(), streams.SliceStream([]*httpclient.StreamEvent{text}))
	require.Error(t, err)
	_, err = collectFingerprintText(t.Context(), streams.SliceStream([]*httpclient.StreamEvent{
		text, {Data: []byte(`{"type":"error"}`)}, {Data: []byte("[DONE]")},
	}))
	require.Error(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = runPlaygroundFingerprint(ctx, "test", 7, testFingerprintDetector{},
		[]lmfpd.Challenge{{Prompt: "never sent"}}, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestPlaygroundFingerprintBankOnlyLoadsFromDisk(t *testing.T) {
	var bank playgroundFingerprintBank
	t.Setenv("AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR", "")
	_, err := bank.load(t.Context())
	require.Error(t, err)
	t.Setenv("AXONHUB_PLAYGROUND_FINGERPRINT_DATA_DIR", t.TempDir())
	for range 2 {
		loaded, err := bank.load(t.Context())
		require.Error(t, err)
		require.Nil(t, loaded)
	}
}

func TestPlaygroundFingerprintHTTPWithPinnedChannel(t *testing.T) {
	var wanted, other atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := wanted.Add(1)
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body.Model != "fixture-model" || len(body.Messages) != 1 || body.Messages[0].Role != "user" {
			t.Errorf("unexpected fingerprint upstream request: %+v; %v", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fp-%d\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"1, 2, 3\"},\"finish_reason\":null}]}\n\n", idx)
		_, _ = fmt.Fprintf(w, "data: {\"id\":\"fp-%d\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":24,\"completion_tokens\":12,\"total_tokens\":36}}\n\n", idx)
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer fallback.Close()

	client := enttest.NewEntClient(t, "sqlite3", "file:fingerprint-playground?mode=memory&_fk=0")
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	ctx := ent.NewContext(authz.WithTestBypass(t.Context()), client)
	p := client.Project.Create().SetName("fp-project").SetStatus(project.StatusActive).SaveX(ctx)
	owner := client.User.Create().SetEmail("fingerprint@example.invalid").SetPassword("unused").SetIsOwner(true).SaveX(ctx)
	makeChannel := func(name, url string, status channel.Status) *ent.Channel {
		return client.Channel.Create().SetName(name).SetType(channel.TypeOpenai).SetBaseURL(url).
			SetCredentials(objects.ChannelCredentials{APIKey: "fake-provider-key"}).
			SetSupportedModels([]string{"fixture-model"}).SetDefaultTestModel("fixture-model").SetStatus(status).SaveX(ctx)
	}
	pinned := makeChannel("fingerprint-pinned", upstream.URL, channel.StatusEnabled)
	unselected := makeChannel("fingerprint-other", fallback.URL, channel.StatusEnabled)
	disabled := makeChannel("fingerprint-disabled", fallback.URL, channel.StatusDisabled)
	client.Project.UpdateOne(p).
		SetProfiles(&objects.ProjectProfiles{ActiveProfile: "restricted", Profiles: []objects.ProjectProfile{{
			Name: "restricted", ChannelIDs: []int{pinned.ID, disabled.ID},
		}}}).SaveX(ctx)
	client.DataStorage.Create().SetName("fp-storage").SetDescription("test storage").SetPrimary(true).SetType(datastorage.TypeDatabase).
		SetSettings(&objects.DataStorageSettings{}).SetStatus(datastorage.StatusActive).SaveX(ctx)
	channels, requests, system, usage := setupSpeechAPITestServices(t, client)
	cache := xcache.Config{Mode: xcache.ModeMemory}
	protection := biz.NewPromptProtectionRuleService(biz.PromptProtectionRuleServiceParams{CacheConfig: cache, Ent: client})
	t.Cleanup(protection.Stop)
	handlers := NewPlaygroundHandlers(PlaygroundHandlersParams{
		ProjectService: biz.NewProjectService(biz.ProjectServiceParams{CacheConfig: cache, Ent: client}),
		ChannelService: channels, RequestService: requests, SystemService: system, UsageLogService: usage,
		PromptService: biz.NewPromptService(biz.PromptServiceParams{Ent: client}), PromptProtectionRuleService: protection,
		HttpClient: httpclient.NewHttpClient(), LiveStreamRegistry: biz.NewLiveStreamRegistry(), ChannelLimiterManager: orchestrator.NewChannelLimiterManager(),
	})
	handlers.fingerprint.detector = testFingerprintDetector{func(outputs []lmfpd.Output, strict bool) (*lmfpd.Analysis, error) {
		require.False(t, strict)
		require.Len(t, outputs, 3)
		for _, sample := range outputs {
			require.Equal(t, "1, 2, 3", sample.Text)
		}
		return &lmfpd.Analysis{Decision: "scored", UsedOutputs: 3}, nil
	}}

	router := gin.New()
	router.Use(middleware.WithEntClient(client), middleware.WithProjectID(), middleware.WithSource(request.SourcePlayground))
	router.POST("/admin/playground/fingerprint", handlers.ModelFingerprint)
	send := func(channelID objects.GUID, model string, caller *ent.User) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"channel_id":%q,"model":%q}`, fmt.Sprintf("gid://axonhub/%s/%d", channelID.Type, channelID.ID), model)
		r := httptest.NewRequest(http.MethodPost, "/admin/playground/fingerprint", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Project-ID", fmt.Sprintf("gid://axonhub/%s/%d", ent.TypeProject, p.ID))
		r = r.WithContext(contexts.WithUser(ctx, caller))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}

	require.Equal(t, http.StatusBadRequest, send(objects.GUID{Type: ent.TypeProject, ID: pinned.ID}, "fixture-model", owner).Code)
	require.Equal(t, http.StatusForbidden, send(objects.GUID{Type: ent.TypeChannel, ID: pinned.ID}, "fixture-model", &ent.User{ID: 992}).Code)
	for _, id := range []int{disabled.ID, unselected.ID} {
		w := send(objects.GUID{Type: ent.TypeChannel, ID: id}, "fixture-model", owner)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), `"decision":"unscorable"`)
	}
	require.Zero(t, wanted.Load())
	require.Zero(t, other.Load())

	w := send(objects.GUID{Type: ent.TypeChannel, ID: pinned.ID}, "fixture-model", owner)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"decision":"scored"`)
	require.EqualValues(t, 3, wanted.Load())
	require.Zero(t, other.Load())

	rows := client.Request.Query().Where(request.SourceEQ(request.SourcePlayground), request.StatusEQ(request.StatusCompleted)).AllX(ctx)
	require.Len(t, rows, 3)
	require.Equal(t, 3, client.UsageLog.Query().CountX(ctx))
}
