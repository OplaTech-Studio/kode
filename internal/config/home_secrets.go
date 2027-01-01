package config

// HomeSecrets are credential stores, shell and REPL histories, and other
// tools' state under the user's home that a sandboxed command never needs to
// read. Paths that do not exist cost one inert rule. Each entry is matched as a
// subpath, so a file name such as .netrc covers that file only.
var HomeSecrets = []string{
	".kode", ".ssh", ".aws", ".gnupg", ".netrc", ".git-credentials",
	".docker", ".kube", ".npmrc", ".yarnrc", ".yarnrc.yml", ".pypirc",
	".cache/huggingface/token", ".cache/huggingface/stored_tokens",
	".gem/credentials", ".m2/settings.xml", ".cargo/credentials", ".cargo/credentials.toml",
	".terraform.d", ".vault-token", ".pgpass", ".my.cnf", ".azure",
	".config/gh", ".config/op", ".config/gcloud",
	// Where git keeps them beside .git-credentials. Its settings next to it stay: git reads them.
	".config/git/credentials",
	".config/glab-cli", ".config/hub", ".config/rclone", ".config/containers/auth.json", ".config/doctl", ".config/hcloud", ".config/sops",
	".password-store", ".local/share/keyrings", ".local/share/kwalletd",
	".mozilla", ".thunderbird", ".config/google-chrome", ".config/chromium", ".config/BraveSoftware", ".config/microsoft-edge",
	".codex", ".claude", ".gemini",
	".zsh_history", ".zsh_sessions", ".bash_history", ".bash_sessions", ".local/share/fish/fish_history", ".python_history",
	".node_repl_history", ".psql_history", ".mysql_history", ".lesshst",
	"Library/Application Support", "Library/Cookies", "Library/Keychains", "Library/Mail", "Library/Messages",
}
