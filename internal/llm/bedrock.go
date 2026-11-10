// Package llm — BedrockLLM: Claude via Amazon Bedrock.
package llm

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/bedrock"
	"github.com/anthropics/anthropic-sdk-go/option"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
)

// bedrockProfilePrefixes are the cross-region inference-profile prefixes a
// Bedrock model id can carry.
var bedrockProfilePrefixes = []string{"global.", "us.", "eu.", "apac.", "jp.", "au."}

// defaultBedrockModel returns the Bedrock model ID used when SHMEM_QA_MODEL /
// SHMEM_LLM_MODEL is unset, chosen for the given AWS region: Claude Haiku 5.5
// through the inference profile for the region's geography (us, eu, jp, au),
// or the global profile where there is none. AWS sets access to Haiku 5.5
// per account, so NewBedrockLLM pairs it with fallbackBedrockModel, the
// Haiku 4.5 profile every Bedrock customer can use.
func defaultBedrockModel(region string) string {
	const base = "anthropic.claude-haiku-5-5"
	switch {
	case strings.HasPrefix(region, "us-"), region == "ca-central-1":
		return "us." + base
	case strings.HasPrefix(region, "eu-"):
		return "eu." + base
	case region == "ap-northeast-1", region == "ap-northeast-3":
		return "jp." + base
	case region == "ap-southeast-2", region == "ap-southeast-4":
		return "au." + base
	default:
		return "global." + base
	}
}

// fallbackBedrockModel returns the Haiku 4.5 inference profile for the
// region, used when the account can't invoke defaultBedrockModel.
//
// Current Anthropic models on Bedrock are published as cross-region inference
// profiles, NOT on-demand foundation models — so the bare foundation-model ID
// (`anthropic.claude-haiku-4-5-20251001-v1:0`) is rejected on invoke with
// "The provided model identifier is invalid" / "on-demand throughput isn't
// supported". Invocation must target the region-partition inference profile,
// which prefixes the model ID with `us.` / `eu.` / `apac.`. We pick the prefix
// from the region so the default works out of the box in each partition; users
// in other partitions (or wanting a different model) override via SHMEM_QA_MODEL.
func fallbackBedrockModel(region string) string {
	const base = "anthropic.claude-haiku-4-5-20251001-v1:0"
	switch {
	case strings.HasPrefix(region, "eu-"):
		return "eu." + base
	case strings.HasPrefix(region, "ap-"):
		return "apac." + base
	default:
		// us-*, us-gov-*, and anything unrecognized default to the US profile.
		return "us." + base
	}
}

// NewBedrockLLM builds an LLM backed by Amazon Bedrock. Bedrock serves the
// same Messages API as the first-party Anthropic API, so this reuses
// AnthropicLLM's request/retry logic wholesale — only client construction
// differs (AWS SigV4 signing + the Bedrock runtime endpoint, wired by the
// SDK's bedrock backend).
//
// Credentials come from the standard AWS credential chain (env vars, shared
// config/credentials profile, SSO, assumed role, IMDS), so an AWS SSO profile
// works out of the box once `aws sso login` has been run and the profile is
// selected via AWS_PROFILE. AWS_BEARER_TOKEN_BEDROCK is also honored by the
// SDK as a bearer-token alternative to SigV4.
//
// region resolves from the argument, then SHMEM_AWS_REGION, then the AWS chain
// (AWS_REGION / profile region). SHMEM_AWS_AUTH_REFRESH, if set, names a
// command run once before the client is built to refresh credentials (for SSO
// sessions that expire) — mirroring Claude Code's awsAuthRefresh.
func NewBedrockLLM(model string, maxTokens int, region string) (*AnthropicLLM, error) {
	if maxTokens <= 0 {
		maxTokens = 512
	}
	if region == "" {
		region = os.Getenv("SHMEM_AWS_REGION")
	}

	// Opt-in credential refresh before we resolve the AWS config.
	if err := runAWSAuthRefresh(); err != nil {
		return nil, err
	}

	ctx := context.Background()
	var loadOpts []func(*awsconfig.LoadOptions) error
	if region != "" {
		loadOpts = append(loadOpts, awsconfig.WithRegion(region))
	}
	// Load the config ourselves rather than via bedrock.WithLoadDefaultConfig,
	// which panics on a load error; we want a clean returned error.
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return nil, fmt.Errorf("bedrock: load AWS config: %w", err)
	}
	if awsCfg.Region == "" {
		return nil, fmt.Errorf("bedrock: no AWS region configured — set SHMEM_AWS_REGION or AWS_REGION, or specify a region in your AWS profile")
	}

	// Resolve the default model only now that the region is known — the valid
	// inference-profile prefix depends on the region partition. See defaultBedrockModel.
	fallback := ""
	if model == "" {
		model = defaultBedrockModel(awsCfg.Region)
		fallback = fallbackBedrockModel(awsCfg.Region)
	}

	client := anthropic.NewClient(
		option.WithMaxRetries(3),
		bedrock.WithConfig(awsCfg),
	)

	a := &AnthropicLLM{
		Model:      model,
		MaxTokens:  maxTokens,
		MaxRetries: 3,
		Provider:   "bedrock",
		client:     client,

		fallbackModel: fallback,
	}
	a.BaseLLM = BaseLLM{
		Call:             a.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return a, nil
}

// runAWSAuthRefresh executes SHMEM_AWS_AUTH_REFRESH (if set) via `sh -c` to
// refresh AWS credentials before the Bedrock client is built. No-op when
// unset. Keep the command fast and non-interactive — it runs on every shmem
// invocation (including hooks) when configured. Bounded timeout so a
// misbehaving command can't hang every call.
func runAWSAuthRefresh() error {
	cmdStr := strings.TrimSpace(os.Getenv("SHMEM_AWS_AUTH_REFRESH"))
	if cmdStr == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", cmdStr)
	cmd.Stdout = io.Discard // the command refreshes creds on disk; discard its stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("SHMEM_AWS_AUTH_REFRESH command failed: %w", err)
	}
	return nil
}
