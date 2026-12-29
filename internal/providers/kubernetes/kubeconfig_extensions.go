package kubernetes

import (
	"encoding/json"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd/api"
)

const cfgctlExtensionKey = "cfgctl.io/metadata"

type cfgctlMetadata struct {
	ManagedBy   string `json:"managed-by"`
	GeneratedAt string `json:"generated-at"`
	Source      string `json:"source"`
}

func newCfgctlExtension(source string) runtime.Object {
	meta := cfgctlMetadata{
		ManagedBy:   "cfgctl",
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		Source:      source,
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		raw = []byte(`{"managed-by":"cfgctl"}`)
	}
	return &runtime.Unknown{Raw: raw, ContentType: "application/json"}
}

func isCfgctlManaged(extensions map[string]runtime.Object) bool {
	if extensions == nil {
		return false
	}
	_, ok := extensions[cfgctlExtensionKey]
	return ok
}

func stampCfgctlExtensions(config *api.Config, source string) {
	if config == nil {
		return
	}

	ext := newCfgctlExtension(source)

	for _, cluster := range config.Clusters {
		if cluster.Extensions == nil {
			cluster.Extensions = make(map[string]runtime.Object)
		}
		cluster.Extensions[cfgctlExtensionKey] = ext
	}

	for _, authInfo := range config.AuthInfos {
		if authInfo.Extensions == nil {
			authInfo.Extensions = make(map[string]runtime.Object)
		}
		authInfo.Extensions[cfgctlExtensionKey] = ext
	}

	for _, ctx := range config.Contexts {
		if ctx.Extensions == nil {
			ctx.Extensions = make(map[string]runtime.Object)
		}
		ctx.Extensions[cfgctlExtensionKey] = ext
	}
}

// preserveUnmanagedEntries copies entries from existing that are not managed by
// cfgctl into target, without overwriting entries already present in target.
func preserveUnmanagedEntries(target, existing *api.Config) {
	if target == nil || existing == nil {
		return
	}

	ensureKubeconfigDefaults(target)
	ensureKubeconfigDefaults(existing)

	copyUnmanaged(target.Clusters, existing.Clusters, func(c *api.Cluster) map[string]runtime.Object { return c.Extensions })
	copyUnmanaged(target.AuthInfos, existing.AuthInfos, func(a *api.AuthInfo) map[string]runtime.Object { return a.Extensions })
	copyUnmanaged(target.Contexts, existing.Contexts, func(c *api.Context) map[string]runtime.Object { return c.Extensions })

	if existing.CurrentContext != "" && target.CurrentContext == "" {
		if ctx, ok := existing.Contexts[existing.CurrentContext]; ok {
			if !isCfgctlManaged(ctx.Extensions) {
				target.CurrentContext = existing.CurrentContext
			}
		}
	}

	if !preferencesEmpty(existing.Preferences) && preferencesEmpty(target.Preferences) {
		target.Preferences = existing.Preferences
	}

	for key, val := range existing.Extensions {
		if key == cfgctlExtensionKey {
			continue
		}
		if _, exists := target.Extensions[key]; !exists {
			target.Extensions[key] = val
		}
	}
}

// copyUnmanaged copies the entries that cfgctl doesn't manage and that target doesn't already have.
func copyUnmanaged[T any](target, existing map[string]T, extensions func(T) map[string]runtime.Object) {
	for name, entry := range existing {
		if isCfgctlManaged(extensions(entry)) {
			continue
		}
		if _, exists := target[name]; !exists {
			target[name] = entry
		}
	}
}
