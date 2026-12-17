// Package foundry discovers synchronous, OpenAI-compatible chat deployments in
// Azure AI Foundry (Cognitive Services) using an explicit Entra client-secret
// identity. The configured account is the anchor: the OpenAI and AI Services
// accounts of its resource group are discovered as well, each with its own
// inference endpoint, so a deployment in a neighbouring account or region needs
// no further configuration. The package never sends inference requests itself.
package foundry

import (
	"fmt"
	"strings"
	"time"
)

// Identity is the service principal that may read the Foundry account. The
// client secret is supplied through the environment and never persisted.
type Identity struct {
	ResourceID   string
	TenantID     string
	ClientID     string
	ClientSecret string `json:"-"`
}

// Configured reports whether any identity field was supplied at all, which is
// what switches the application into Foundry mode.
func (i Identity) Configured() bool {
	return strings.TrimSpace(i.ResourceID) != "" || strings.TrimSpace(i.TenantID) != "" ||
		strings.TrimSpace(i.ClientID) != "" || strings.TrimSpace(i.ClientSecret) != ""
}

// Account is one Cognitive Services account whose deployments were read. Every
// account has its own inference endpoint, which can live in another region.
type Account struct {
	ResourceID string `json:"resource_id"`
	Name       string `json:"name"`
	Location   string `json:"location,omitempty"`
	Endpoint   string `json:"endpoint"`
	// Anchor marks the account named by the configured resource ID.
	Anchor      bool         `json:"anchor"`
	Deployments []Deployment `json:"-"`
}

// Warning is a non-fatal discovery problem. The code lets the UI show it in the
// user's language; the message is the English fallback.
type Warning struct {
	Code    string `json:"code"`
	Account string `json:"account,omitempty"`
	Message string `json:"message"`
}

// Warning codes.
const (
	// WarnGroupDenied: the resource group could not be listed, usually because
	// the identity lacks Reader on it.
	WarnGroupDenied = "group_denied"
	// WarnGroupFailed: listing the resource group failed for another reason.
	WarnGroupFailed = "group_failed"
	// WarnAccountFailed: one account could not be read.
	WarnAccountFailed = "account_failed"
	// WarnAccountStale: an account's last known deployments are shown because
	// reading it failed.
	WarnAccountStale = "account_stale"
	// WarnTimeout: discovery stopped at its time limit.
	WarnTimeout = "timeout"
)

// Snapshot is one successful discovery result. The anchor account named by the
// resource ID is always present; the other OpenAI and AI Services accounts of
// its resource group follow when the identity may list the group.
type Snapshot struct {
	// ResourceID and Endpoint describe the anchor account.
	ResourceID string    `json:"resource_id"`
	Endpoint   string    `json:"endpoint"`
	Accounts   []Account `json:"accounts"`
	// Deployments lists the chat deployments of every account, each tagged with
	// its account.
	Deployments []Deployment `json:"deployments"`
	Warnings    []Warning    `json:"warnings,omitempty"`
	RefreshedAt time.Time    `json:"refreshed_at"`
}

// Deployment is a single model deployment of an account. Its name is unique
// only together with its account.
type Deployment struct {
	Name     string `json:"name"`
	Account  string `json:"account"`
	Location string `json:"location,omitempty"`
	// ModelName is the underlying model, which may differ from the deployment name.
	ModelName         string            `json:"model_name"`
	ModelFormat       string            `json:"model_format"`
	ModelVersion      string            `json:"model_version"`
	ProvisioningState string            `json:"-"`
	SKU               string            `json:"-"`
	Capabilities      map[string]string `json:"-"`
	// Reasoning marks a deployment whose model only accepts its default
	// sampling parameters, so callers must not send a temperature.
	Reasoning bool `json:"reasoning"`
}

// account returns the account with the given name, ignoring case.
func (s Snapshot) account(name string) (Account, bool) {
	for _, a := range s.Accounts {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return Account{}, false
}

func (a Account) find(name string) (Deployment, bool) {
	for _, d := range a.Deployments {
		if d.Name == name {
			return d, true
		}
	}
	return Deployment{}, false
}

// Resolve maps a stored selection to the account that serves it and reports
// whether the catalog lists the deployment. A selection without an account
// (stored before accounts were tracked) belongs to the anchor account, or else
// to the only account that has a deployment of that name. A deployment that no
// account lists falls back to the anchor so a stale catalog never blocks a
// valid choice; only an account the group does not contain is an error.
func (s Snapshot) Resolve(account, name string) (Account, Deployment, bool, error) {
	account, name = strings.TrimSpace(account), strings.TrimSpace(name)
	if account != "" {
		a, ok := s.account(account)
		if !ok {
			return Account{}, Deployment{}, false, fmt.Errorf(
				"the Azure account %q of the selected deployment was not found; reload the deployments in the settings", account)
		}
		d, listed := a.find(name)
		return a, d, listed, nil
	}
	var anchor Account
	var others []Account
	for _, a := range s.Accounts {
		if a.Anchor {
			anchor = a
		} else {
			others = append(others, a)
		}
	}
	if d, ok := anchor.find(name); ok {
		return anchor, d, true, nil
	}
	var found []Account
	var deployment Deployment
	for _, a := range others {
		if d, ok := a.find(name); ok {
			found, deployment = append(found, a), d
		}
	}
	switch len(found) {
	case 1:
		return found[0], deployment, true, nil
	case 0:
		return anchor, Deployment{}, false, nil
	}
	return Account{}, Deployment{}, false, fmt.Errorf(
		"several Azure accounts have a deployment named %q; select it again in the settings", name)
}

// OpenAI profiles are deliberately finite. The boolean marks a reasoning model
// that rejects a custom temperature. Aliases never identify a model or its
// request options.
var chatProfiles = map[string]bool{
	"gpt-35-turbo": false, "gpt-3.5-turbo": false,
	"gpt-4": false, "gpt-4-32k": false, "gpt-4-turbo": false,
	"gpt-4-turbo-preview": false, "gpt-4o": false, "gpt-4o-mini": false,
	"gpt-4.1": false, "gpt-4.1-mini": false, "gpt-4.1-nano": false,
	"gpt-4.5-preview": false,
	"gpt-5":           true, "gpt-5-mini": true, "gpt-5-nano": true,
	"gpt-5-chat": false, "gpt-5-chat-latest": false,
	"gpt-5.1": true, "gpt-5.1-chat": false,
	"gpt-5.2": true, "gpt-5.2-chat": false,

	"gpt-5.4": true, "gpt-5.4-mini": true, "gpt-5.4-nano": true,
	"gpt-5.5": true,

	"gpt-5.6-sol": true, "gpt-5.6-terra": true, "gpt-5.6-luna": true,

	"gpt-6-astra": true, "gpt-6.2-astra": true, "gpt-6.3-astra": true,

	"gpt-chat-latest": false,

	"o1": true, "o1-mini": true, "o1-preview": true,
	"o3": true, "o3-mini": true, "o4-mini": true,
	"model-router": true,
}

// compatibleChatProfiles are publisher/model pairs that serve the chat
// completions protocol. They establish chat compatibility, not support for
// sampling parameters.
var compatibleChatProfiles = map[string]string{
	"deepseek-r1":                            "deepseek",
	"deepseek-r1-0528":                       "deepseek",
	"deepseek-v3":                            "deepseek",
	"deepseek-v3-0324":                       "deepseek",
	"deepseek-v3.1":                          "deepseek",
	"deepseek-v3.2":                          "deepseek",
	"phi-4":                                  "microsoft",
	"phi-4-mini-instruct":                    "microsoft",
	"phi-4-reasoning":                        "microsoft",
	"phi-4-mini-reasoning":                   "microsoft",
	"phi-4-multimodal-instruct":              "microsoft",
	"phi-3.5-mini-instruct":                  "microsoft",
	"phi-3.5-moe-instruct":                   "microsoft",
	"phi-3.5-vision-instruct":                "microsoft",
	"meta-llama-3.1-8b-instruct":             "meta",
	"meta-llama-3.1-70b-instruct":            "meta",
	"meta-llama-3.1-405b-instruct":           "meta",
	"llama-3.3-70b-instruct":                 "meta",
	"llama-3.2-11b-vision-instruct":          "meta",
	"llama-3.2-90b-vision-instruct":          "meta",
	"llama-4-scout-17b-16e-instruct":         "meta",
	"llama-4-maverick-17b-128e-instruct-fp8": "meta",
	"mistral-large":                          "mistral",
	"mistral-large-2407":                     "mistral",
	"mistral-large-2411":                     "mistral",
	"mistral-small":                          "mistral",
	"mistral-small-2503":                     "mistral",
	"mistral-medium-2505":                    "mistral",
	"mistral-nemo":                           "mistral",
	"codestral-2501":                         "mistral",
	"pixtral-large-2411":                     "mistral",
	"command-r":                              "cohere",
	"command-r-plus":                         "cohere",
	"command-r-08-2024":                      "cohere",
	"command-r-plus-08-2024":                 "cohere",
	"command-a-03-2025":                      "cohere",
	"cohere-command-r":                       "cohere",
	"cohere-command-r-plus":                  "cohere",
	"cohere-command-a":                       "cohere",
	"grok-3":                                 "xai",
	"grok-3-mini":                            "xai",
	"grok-4":                                 "xai",
	"grok-4.3":                               "xai",
	"grok-4-fast-reasoning":                  "xai",
	"grok-4-fast-non-reasoning":              "xai",
}

// canonicalModel strips a trailing release date so dated model names map onto
// their profile.
func canonicalModel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if len(name) > 11 && name[len(name)-11] == '-' {
		if _, err := time.Parse("2006-01-02", name[len(name)-10:]); err == nil {
			return name[:len(name)-11]
		}
	}
	return name
}

func capabilityKey(s string) string {
	return strings.NewReplacer("-", "", "_", "", " ", "").Replace(strings.ToLower(strings.TrimSpace(s)))
}

// capability reports whether any of the given capability names is present, and
// whether it is both enabled and a value this code understands.
func (d Deployment) capability(names ...string) (present, enabled, valid bool) {
	enabled, valid = true, true
	for key, value := range d.Capabilities {
		for _, name := range names {
			if capabilityKey(key) != name {
				continue
			}
			present = true
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "true":
			case "false":
				enabled = false
			default:
				enabled, valid = false, false
			}
		}
	}
	return present, present && enabled, present && valid
}

// SupportsChat reports whether the deployment can serve synchronous chat
// completions. Anything unrecognised is rejected rather than guessed, so an
// unusable deployment never reaches the selection list.
func (d Deployment) SupportsChat() bool {
	format := capabilityKey(d.ModelFormat)
	if format == "mistralai" {
		format = "mistral"
	}
	if !strings.EqualFold(d.ProvisioningState, "Succeeded") ||
		format == "" || strings.Contains(format, "anthropic") ||
		strings.Contains(strings.ToLower(d.SKU), "batch") {
		return false
	}
	for _, key := range []string{"batchonly", "responsesonly"} {
		if present, enabled, valid := d.capability(key); present && (!valid || enabled) {
			return false
		}
	}
	compatibleProtocol := false
	for key, value := range d.Capabilities {
		if k := capabilityKey(key); k == "protocol" || k == "inferenceprotocol" {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "openai", "openai-compatible", "openai-v1", "openai_v1":
				compatibleProtocol = true
			default:
				return false
			}
		}
	}
	model := canonicalModel(d.ModelName)
	if model == "" || strings.HasSuffix(model, "-pro") ||
		strings.Contains(model, "codex") || model == "computer-use-preview" ||
		model == "gpt-35-turbo-instruct" || model == "gpt-3.5-turbo-instruct" {
		return false
	}
	for _, excluded := range []string{"embedding", "embed", "image", "dall-e", "audio",
		"realtime", "transcri", "whisper", "tts", "sora", "batch", "claude", "responses"} {
		if strings.Contains(model+"-"+strings.ToLower(d.ModelVersion), excluded) {
			return false
		}
	}
	present, enabled, valid := d.capability("chatcompletion", "chatcompletions")
	if present && (!valid || !enabled) {
		return false
	}
	if _, known := chatProfiles[model]; known {
		return format == "openai"
	}
	if expected, known := compatibleChatProfiles[model]; known {
		return format == expected
	}
	// Unlike a known publisher/model pair, an unfamiliar non-OpenAI model must
	// explicitly advertise both the protocol and the chat operation.
	return present && enabled && valid && (format == "openai" || compatibleProtocol)
}

// reasoningSafe reports whether a custom temperature must be omitted. Non-OpenAI
// and metadata-only profiles have unknown sampling constraints, so they are
// treated like reasoning models and keep their defaults.
func (d Deployment) reasoningSafe() bool {
	reasoning, known := chatProfiles[canonicalModel(d.ModelName)]
	return !known || reasoning
}

// KnownReasoning reports whether the model name is a known OpenAI reasoning
// model, which must be sent neither a temperature nor max_tokens. Unknown names
// return false, so a manually configured endpoint keeps its defaults and relies
// on the runtime retry instead.
func KnownReasoning(model string) bool {
	return chatProfiles[canonicalModel(model)]
}
