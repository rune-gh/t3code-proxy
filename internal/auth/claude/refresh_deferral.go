package claude

import baseauth "github.com/rune-oai/t3code-proxy/internal/auth"

// ErrClaudeRefreshDeferred indicates Claude OAuth renewal should be deferred and retried later.
var ErrClaudeRefreshDeferred = baseauth.ErrRefreshDeferred
