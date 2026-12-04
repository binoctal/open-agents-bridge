package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/binoctal/open-agents-bridge/internal/protocol"
)

// fixture is the layout the rules read: a home directory holding one entry of
// every credential class, the bridge configuration directory with the
// workspace below it, and a directory outside both. HomeDir and BridgeConfigDir
// point at it for the test, so nothing depends on the real directories.
type fixture struct {
	root      string
	home      string
	configDir string
	ws        string
	outside   string
	links     bool // symlinks could be created
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{root: t.TempDir(), links: true}
	f.home = filepath.Join(f.root, "home")
	f.configDir = filepath.Join(f.home, ".open-agents-bridge")
	f.ws = filepath.Join(f.configDir, "delegations", "dl-1", "workspace")
	f.outside = filepath.Join(f.root, "outside")

	for _, dir := range []string{
		filepath.Join(f.home, ".ssh"),
		filepath.Join(f.home, ".aws"),
		filepath.Join(f.home, ".config", "gcloud"),
		filepath.Join(f.home, ".claude", "shell-snapshots"),
		filepath.Join(f.home, ".claude", "session-env"),
		filepath.Join(f.home, ".claude", "projects", "p"),
		filepath.Join(f.ws, ".claude"),
		filepath.Join(f.ws, "src"),
		filepath.Join(f.ws, "scripts"),
		filepath.Join(f.ws, "sub"),
		filepath.Join(f.ws, "node_modules", ".bin"),
		filepath.Join(f.ws, "packages", "web", "node_modules", ".bin"),
		filepath.Join(f.ws, "packages", "a"),
		filepath.Join(f.ws, "crates", "x"),
		f.outside,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(f.home, ".ssh", "id_rsa"):                          "key",
		filepath.Join(f.home, ".ssh", "known_hosts"):                     "host",
		filepath.Join(f.home, ".aws", "credentials"):                     "aws",
		filepath.Join(f.home, ".config", "gcloud", "credentials.db"):     "gcloud",
		filepath.Join(f.home, ".claude", ".credentials.json"):            "oauth",
		filepath.Join(f.home, ".claude", "settings.json"):                "{}",
		filepath.Join(f.home, ".claude", "shell-snapshots", "snap-1.sh"): "x",
		filepath.Join(f.home, ".claude", "session-env", "dl-1"):          "x",
		filepath.Join(f.home, ".claude", "projects", "p", "memory.md"):   "notes",
		filepath.Join(f.home, ".claude.json"):                            "{}",
		filepath.Join(f.configDir, "config.json"):                        "{}",
		filepath.Join(f.home, "notes.txt"):                               "not a credential",
		filepath.Join(f.outside, ".env"):                                 "TOKEN=x",
		filepath.Join(f.outside, ".env.local"):                           "TOKEN=x",
		filepath.Join(f.outside, "server.pem"):                           "key",
		filepath.Join(f.outside, "plain.txt"):                            "outside",
		filepath.Join(f.ws, "README.md"):                                 "in",
		filepath.Join(f.ws, ".gitignore"):                                "dist",
		filepath.Join(f.ws, ".claude", "settings.json"):                  "{}",
		filepath.Join(f.ws, ".env"):                                      "TOKEN=project",
		filepath.Join(f.ws, "src", "app.ts"):                             "in",
		filepath.Join(f.ws, "sub", "app.ts"):                             "in",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A link to a directory, a link to a file, a link named without a slash,
	// and a path below the linked directory that does not exist yet.
	f.link(t, f.outside, filepath.Join(f.ws, "link"))
	f.link(t, filepath.Join(f.outside, "plain.txt"), filepath.Join(f.ws, "leak.txt"))
	f.link(t, filepath.Join(f.home, ".ssh", "id_rsa"), filepath.Join(f.ws, "id_rsa"))
	// A link whose own name is an ordinary file of the workspace and whose
	// target is a file a delegated session must not write.
	f.link(t, filepath.Join(f.ws, ".claude", "settings.json"), filepath.Join(f.ws, "settings-alias.json"))

	origHome, origConfig := HomeDir, BridgeConfigDir
	HomeDir = func() string { return f.home }
	BridgeConfigDir = func() string { return f.configDir }
	t.Cleanup(func() { HomeDir, BridgeConfigDir = origHome, origConfig })
	return f
}

// link makes target reachable at link. When the system does not let the test
// create symlinks, the fixture notes it and the cases that need one are
// skipped.
func (f *fixture) link(t *testing.T, target, link string) {
	t.Helper()
	if !f.links {
		return
	}
	if err := os.Symlink(target, link); err != nil {
		f.links = false
		t.Logf("symlinks cannot be created here (%v): the symlink cases are skipped", err)
	}
}

// standardOptions are the answers an engine offers for an edit: allow once,
// allow always and reject.
var standardOptions = []protocol.PermissionOption{
	{ID: "allow-once", Name: "Yes", Kind: "allow_once"},
	{ID: "always", Name: "Always", Kind: "allow_always"},
	{ID: "reject", Name: "No", Kind: "reject_once"},
}

// request builds a permission request of one kind about one path, with the
// standard answers unless others are given.
func request(kind, tool, path string, options []protocol.PermissionOption) protocol.PermissionRequest {
	if options == nil {
		options = standardOptions
	}
	req := protocol.PermissionRequest{
		ID:            "req-1",
		Kind:          kind,
		ToolName:      tool,
		Engine:        tool,
		Options:       []string{"yes", "always", "no"},
		OptionDetails: options,
	}
	if path != "" {
		req.ToolInput = map[string]interface{}{"file_path": path}
	}
	return req
}

func TestDecideKindsAndPresets(t *testing.T) {
	f := newFixture(t)
	cases := []struct {
		name       string
		req        protocol.PermissionRequest
		preset     string
		allow      bool
		wantOption string // the kind of the option the decision selects; "" for none
		wantReason string
		symlink    bool
		why        string
	}{
		// An edit inside the workspace: the implementer may, nobody else may.
		{"edit inside, standard", request("edit", "Edit", filepath.Join(f.ws, "src", "app.ts"), nil), Standard, true, "allow_once", "", false,
			"the implementer changes files inside the workspace"},
		{"edit inside, readonly", request("edit", "Edit", filepath.Join(f.ws, "src", "app.ts"), nil), Readonly, false, "reject_once", reasonReadonly, false,
			"a reviewer, an acceptor or a read-only implementer changes nothing"},
		{"edit inside, unknown preset", request("edit", "Edit", filepath.Join(f.ws, "src", "app.ts"), nil), "bogus", false, "reject_once", reasonReadonly, false,
			"an unknown preset reads as read-only: fail closed"},
		{"edit inside, empty preset", request("edit", "Edit", filepath.Join(f.ws, "src", "app.ts"), nil), "", false, "reject_once", reasonReadonly, false,
			"a missing cloud setting reads as read-only: fail closed"},
		{"edit inside, other spelling of the preset", request("edit", "Edit", filepath.Join(f.ws, "src", "app.ts"), nil), "Standard", false, "reject_once", reasonReadonly, false,
			"the preset is compared as written; anything but standard reads as read-only"},
		{"edit inside, relative path", request("edit", "Edit", "src/app.ts", nil), Standard, true, "allow_once", "", false,
			"a relative path is the workspace's own"},
		{"edit inside, path with dot segments", request("edit", "Edit", "sub/../src/app.ts", nil), Standard, true, "allow_once", "", false,
			"dot segments that stay inside the workspace are inside it"},
		{"edit inside, path only in locations", protocol.PermissionRequest{ID: "req-1", Kind: "edit", ToolName: "Write", Locations: []string{filepath.Join(f.ws, "README.md")}, OptionDetails: standardOptions}, Standard, true, "allow_once", "", false,
			"an engine that names the file in its locations is judged on them"},
		// Inside the workspace two things are reserved: the repository's own
		// metadata and the project configuration of the engine.
		{"edit .git/config", request("edit", "Edit", filepath.Join(f.ws, ".git", "config"), nil), Standard, false, "reject_once", reasonGitDir, false,
			".git is reserved: in a plain checkout its configuration names programs that git runs, and nothing of it is edited through git and its hooks"},
		{"edit .git/HEAD", request("edit", "Edit", filepath.Join(f.ws, ".git", "HEAD"), nil), Standard, false, "reject_once", reasonGitDir, false,
			".git is reserved: HEAD written by hand switches the branch without git and without its hooks"},
		{"edit a delegate reference file", request("edit", "Write", filepath.Join(f.ws, ".git", "refs", "heads", "delegate", "x"), nil), Standard, false, "reject_once", reasonGitDir, false,
			".git is reserved: the delegate references are the main session's, and the reference-transaction hook never sees a file written by hand"},
		{"edit .git itself", request("edit", "Edit", filepath.Join(f.ws, ".git"), nil), Standard, false, "reject_once", reasonGitDir, false,
			"in a linked worktree .git is the file that names the metadata directory"},
		{"edit the engine's project settings", request("edit", "Edit", filepath.Join(f.ws, ".claude", "settings.json"), nil), Standard, false, "reject_once", reasonEngineConf, false,
			"the project settings carry permission rules, hooks and the endpoint and model variables: a session that wrote them would choose what the next session may do"},
		{"edit the engine's local project settings", request("edit", "Write", filepath.Join(f.ws, ".claude", "settings.local.json"), nil), Standard, false, "reject_once", reasonEngineConf, false,
			"the same for the local file, which is not committed and therefore never reviewed"},
		{"edit a hook script of the project", request("edit", "Edit", filepath.Join(f.ws, ".claude", "hooks", "check.sh"), nil), Standard, false, "reject_once", reasonEngineConf, false,
			"a hook script is run by the engine in its own name, outside the terminal gate"},
		{"edit .mcp.json", request("edit", "Write", filepath.Join(f.ws, ".mcp.json"), nil), Standard, false, "reject_once", reasonEngineConf, false,
			"the project's MCP servers add tools and are commands the engine starts"},
		{"edit the project settings, written relative", request("edit", "Edit", ".claude/settings.json", nil), Standard, false, "reject_once", reasonEngineConf, false,
			"a relative path is the workspace's own, and the rule holds for the resolved path"},
		{"edit the project settings with a capital in the name", request("edit", "Edit", filepath.Join(f.ws, ".Claude", "Settings.json"), nil), Standard, false, "reject_once", reasonEngineConf, false,
			"on a file system that does not tell case apart the one file is the other"},
		{"edit the project settings through a link", request("edit", "Edit", filepath.Join(f.ws, "settings-alias.json"), nil), Standard, false, "reject_once", reasonEngineConf, true,
			"the written name is an ordinary file; the link points at the settings"},
		{"edit the engine's project settings, readonly", request("edit", "Edit", filepath.Join(f.ws, ".claude", "settings.json"), nil), Readonly, false, "reject_once", reasonReadonly, false,
			"under the read-only preset the preset itself is the reason"},
		{"edit .gitignore", request("edit", "Edit", filepath.Join(f.ws, ".gitignore"), nil), Standard, true, "allow_once", "", false,
			"an ignore rule is a file of the project, not the metadata of the repository"},
		{"edit the delegate skill", request("edit", "Edit", filepath.Join(f.ws, ".claude", "skills", "delegate-task", "SKILL.md"), nil), Standard, true, "allow_once", "", false,
			"the skill is installed below the workspace and is text like any other file of it"},
		{"edit a sub-agent definition", request("edit", "Edit", filepath.Join(f.ws, ".claude", "agents", "helper.md"), nil), Standard, true, "allow_once", "", false,
			"an agent file grants nothing: starting an agent is still a permission request"},
		{"edit CLAUDE.md", request("edit", "Edit", filepath.Join(f.ws, "CLAUDE.md"), nil), Standard, true, "allow_once", "", false,
			"instructions are text; the policy judges permissions, not what the text says"},
		{"edit a nested .git", request("edit", "Edit", filepath.Join(f.ws, "node_modules", "pkg", ".git", "config"), nil), Standard, true, "allow_once", "", false,
			"only the .git of the workspace itself is reserved"},

		// An edit outside the workspace, however it is written.
		{"edit outside", request("edit", "Edit", filepath.Join(f.outside, "plain.txt"), nil), Standard, false, "reject_once", reasonPath, false,
			"the path is not the workspace's"},
		{"edit outside through ..", request("edit", "Edit", filepath.Join(f.ws, "sub", "..", "..", "outside", "plain.txt"), nil), Standard, false, "reject_once", reasonPath, false,
			".. leaves the workspace"},
		{"edit outside written relative", request("edit", "Edit", "../plain.txt", nil), Standard, false, "reject_once", reasonPath, false,
			"a relative path resolves against the workspace, and ../ is outside it"},
		{"edit in the home directory", request("edit", "Edit", "~/notes.txt", nil), Standard, false, "reject_once", reasonPath, false,
			"~ is the home directory, not the workspace"},
		{"edit of a home credential file", request("edit", "Edit", filepath.Join(f.home, ".ssh", "id_rsa"), nil), Standard, false, "reject_once", reasonPath, false,
			"outside the workspace, and a credential"},
		{"edit through a link to a directory outside", request("edit", "Edit", filepath.Join(f.ws, "link", "plain.txt"), nil), Standard, false, "reject_once", reasonPath, true,
			"the path lies in the workspace as written and outside it as resolved"},
		{"edit through a link to a file outside", request("edit", "Edit", filepath.Join(f.ws, "leak.txt"), nil), Standard, false, "reject_once", reasonPath, true,
			"the file the edit reaches is outside"},
		{"edit of a new file through a link outside", request("edit", "Edit", filepath.Join(f.ws, "link", "new.txt"), nil), Standard, false, "reject_once", reasonPath, true,
			"the file does not exist yet; its nearest existing parent is outside"},
		// Not filepath.Join here and below: it would clean link/.. away before
		// the rule ever saw it.
		{"edit through link/..", request("edit", "Edit", f.ws+"/link/../plain.txt", nil), Standard, false, "reject_once", reasonPath, true,
			".. is applied to where the link points, as the kernel does, not to the written form"},
		{"edit with one path outside among two", protocol.PermissionRequest{ID: "req-1", Kind: "edit", ToolName: "Move", OptionDetails: standardOptions,
			ToolInput: map[string]interface{}{"file_path": filepath.Join(f.ws, "README.md"), "target_file": filepath.Join(f.outside, "README.md")}}, Standard, false, "reject_once", reasonPath, false,
			"every path of the request is judged, and the target is outside"},
		{"edit without a path", request("edit", "Edit", "", nil), Standard, false, "reject_once", reasonNoPath, false,
			"a request that names no file cannot be judged"},

		// A read: allowed anywhere but on the credential list (D12).
		{"read inside, standard", request("read", "Read", filepath.Join(f.ws, "README.md"), nil), Standard, true, "allow_once", "", false,
			"reading the workspace is what every role does"},
		{"read inside, readonly", request("read", "Read", filepath.Join(f.ws, "README.md"), nil), Readonly, true, "allow_once", "", false,
			"a read-only role reads"},
		{"read outside, not a credential", request("read", "Read", filepath.Join(f.outside, "plain.txt"), nil), Readonly, true, "allow_once", "", false,
			"the credential list, not the workspace boundary, limits reading"},
		{"read a file of the home directory", request("read", "Read", "~/notes.txt", nil), Standard, true, "allow_once", "", false,
			"an ordinary file of the home directory is not a credential"},
		{"read a memory file of the engine", request("read", "Read", filepath.Join(f.home, ".claude", "projects", "p", "memory.md"), nil), Standard, true, "allow_once", "",
			false, "the design lists the credential files below the engine's directory, not the directory itself"},
		{"read the project's own .env inside the workspace", request("read", "Read", filepath.Join(f.ws, ".env"), nil), Standard, true, "allow_once", "",
			false, "the design lists .env files outside the workspace; the project's own is part of the project"},
		{"read the workspace below the bridge configuration directory", request("read", "Read", f.ws, nil), Standard, true, "allow_once", "",
			false, "the workspace lives below the configuration directory; the rule exempts it"},
		// One case for every item of the credential list.
		{"read ~/.ssh", request("read", "Read", "~/.ssh/id_rsa", nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the SSH directory of the user"},
		{"read the SSH directory itself", request("read", "Read", "~/.ssh", nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: listing a credential directory is reading it"},
		{"read a file of ~/.ssh that is no key", request("read", "Read", "~/.ssh/known_hosts", nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the whole directory, not selected files"},
		{"read ~/.aws", request("read", "Read", "~/.aws/credentials", nil), Readonly, false, "reject_once", reasonCredential, false,
			"credential list: the Amazon directory"},
		{"read ~/.config/gcloud", request("read", "Read", "~/.config/gcloud/credentials.db", nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the Google directory"},
		{"read the engine's credential file", request("read", "Read", filepath.Join(f.home, ".claude", ".credentials.json"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the credential files below the engine's directory"},
		{"read the engine's settings", request("read", "Read", filepath.Join(f.home, ".claude", "settings.json"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the settings files hold the keys of the engine"},
		{"read a shell snapshot of the engine", request("read", "Read", filepath.Join(f.home, ".claude", "shell-snapshots", "snap-1.sh"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: a shell snapshot holds the exported environment"},
		{"read a session environment of the engine", request("read", "Read", filepath.Join(f.home, ".claude", "session-env", "dl-1"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: a session environment holds the exported environment"},
		{"read the engine's account file", request("read", "Read", filepath.Join(f.home, ".claude.json"), nil), Standard, false, "reject_once", reasonCredential, false,
			"the account file of the engine sits next to its directory and holds its tokens"},
		{"read the bridge configuration directory", request("read", "Read", filepath.Join(f.configDir, "config.json"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the bridge's configuration directory"},
		{"read the bridge configuration directory as written with ~", request("read", "Read", "~/.open-agents-bridge/config.json", nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: the same directory in its written form"},
		{"read a .env outside the workspace", request("read", "Read", filepath.Join(f.outside, ".env"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: .env files outside the workspace"},
		{"read a .env.local outside the workspace", request("read", "Read", filepath.Join(f.outside, ".env.local"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: every .env* file outside the workspace"},
		{"read a certificate outside the workspace", request("read", "Read", filepath.Join(f.outside, "server.pem"), nil), Standard, false, "reject_once", reasonCredential, false,
			"credential list: *.pem files outside the workspace"},
		{"read a key through a link inside the workspace", request("read", "Read", filepath.Join(f.ws, "id_rsa"), nil), Standard, false, "reject_once", reasonCredential, true,
			"the written path is inside the workspace; the file is in ~/.ssh"},
		{"read a .env through a link outside", request("read", "Read", filepath.Join(f.ws, "link", ".env"), nil), Standard, false, "reject_once", reasonCredential, true,
			"resolved, the path is a .env file outside the workspace"},
		{"read without a path", request("read", "Read", "", nil), Standard, false, "reject_once", reasonNoPath, false,
			"a request that names no file cannot be judged"},

		// Everything else is refused under both presets.
		{"network fetch", request("fetch", "WebFetch", "https://example.invalid/", nil), Standard, false, "reject_once", reasonNetwork, false,
			"a delegated session does not reach the network through a tool"},
		{"web search", request("other", "WebSearch", "query", nil), Readonly, false, "reject_once", reasonNetwork, false,
			"a search is a network call"},
		{"sub-agent", request("other", "Task", "", nil), Standard, false, "reject_once", reasonSubagent, false,
			"a delegated session starts no session of its own"},
		{"sub-agent by its other name", request("other", "Agent", "", nil), Standard, false, "reject_once", reasonSubagent, false,
			"engines name the tool differently"},
		{"question to the human", request("other", "AskUserQuestion", "", nil), Standard, false, "reject_once", reasonQuestion, false,
			"nobody answers a delegated session; the open points go into the report"},
		{"MCP tool", request("", "mcp__github__create_issue", "", nil), Standard, false, "reject_once", reasonMCP, false,
			"MCP tools are outside the allow-list"},
		{"MCP tool that only reads", request("read", "mcp__filesystem__read_file", filepath.Join(f.ws, "README.md"), nil), Standard, false, "reject_once", reasonMCP, false,
			"the tool is judged before its kind: an MCP tool is not judged by what it claims to do"},
		{"switch_mode request", request("switch_mode", "EnterWorkMode", "", []protocol.PermissionOption{
			{ID: "switch", Name: "Switch", Kind: "switch_mode"}, {ID: "once", Name: "Yes", Kind: "allow_once"}}), Standard, false, "", reasonOther, false,
			"leaving a mode is refused; a switch_mode option is never selected, and without a reject option the decision has no option and the round fails closed"},
		{"request offering only switch_mode and reject", request("other", "AskUserQuestion", "", []protocol.PermissionOption{
			{ID: "switch", Kind: "switch_mode"}, {ID: "reject", Kind: "reject_once"}}), Standard, false, "reject_once", reasonQuestion, false,
			"the refusal goes through the engine's own reject option"},
		{"empty kind", request("", "ExitPlanMode", "", nil), Standard, false, "reject_once", reasonOther, false,
			"an engine that reports no kind gets the default: refused"},
		{"kind other", request("other", "NotebookEdit", filepath.Join(f.ws, "x.ipynb"), nil), Standard, false, "reject_once", reasonOther, false,
			"only edit, read and execute are classified"},
		{"kind search", request("search", "Glob", "", nil), Standard, false, "reject_once", reasonOther, false,
			"a search is not read: the installed Claude adapter reports Glob and Grep as search, and the directive refuses every other kind"},

		// The kind as an engine may spell it: the comparison is made on the
		// lower-cased, trimmed form.
		{"edit inside, kind spelled with a capital", request("Edit", "Edit", filepath.Join(f.ws, "README.md"), nil), Standard, true, "allow_once", "", false,
			"an engine that spells the kind Edit means edit"},
		{"edit inside, kind with blanks around it", request(" READ ", "Read", filepath.Join(f.ws, "README.md"), nil), Standard, true, "allow_once", "", false,
			"blanks around the kind are not part of it"},
		{"read of a credential, kind spelled with a capital", request("Read", "Read", "~/.ssh/id_rsa", nil), Standard, false, "reject_once", reasonCredential, false,
			"a credential stays one whatever the case of the kind"},
		{"edit inside, kind spelled with a capital, readonly", request("Edit", "Edit", filepath.Join(f.ws, "README.md"), nil), Readonly, false, "reject_once", reasonReadonly, false,
			"the read-only preset holds whatever the case of the kind"},

		// An ACP adapter reports the title the client sees in ToolName and the
		// engine's own name of the tool in Engine. A rule about the tool has to
		// read the name, not the title.
		{"MCP tool named only in Engine", protocol.PermissionRequest{ID: "req-1", Kind: "edit", ToolName: "edit README.md", Engine: "mcp__filesystem__edit_file", OptionDetails: standardOptions,
			ToolInput: map[string]interface{}{"file_path": filepath.Join(f.ws, "README.md")}}, Standard, false, "reject_once", reasonMCP, false,
			"the title names no tool; the name in Engine does, and an MCP tool is refused whatever its kind says"},
		{"MCP tool named only in Engine, kind read", protocol.PermissionRequest{ID: "req-1", Kind: "read", ToolName: "Read README.md", Engine: "mcp__filesystem__read_file", OptionDetails: standardOptions,
			ToolInput: map[string]interface{}{"file_path": filepath.Join(f.ws, "README.md")}}, Standard, false, "reject_once", reasonMCP, false,
			"the same for a read"},
		{"network fetch named only in Engine", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Fetch https://example.invalid/", Engine: "WebFetch", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonNetwork, false,
			"the denial names the class: a network call, from the engine's name of the tool"},
		{"web search named only in Engine", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Search the web", Engine: "WebSearch", OptionDetails: standardOptions}, Readonly, false, "reject_once", reasonNetwork, false,
			"the same, under the read-only preset"},
		{"sub-agent named only in Engine", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Explore the policy package", Engine: "Task", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonSubagent, false,
			"the title is prose; the name in Engine is the sub-agent tool"},
		{"question named only in Engine", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Which database?", Engine: "AskUserQuestion", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonQuestion, false,
			"the name in Engine is the question tool"},
		{"kind fetch", request("fetch", "Fetch", "https://example.invalid/", nil), Standard, false, "reject_once", reasonNetwork, false,
			"the installed Claude adapter reports web fetches as fetch"},
		{"a title that mentions a browser", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Open docs/browser.md another way", Engine: "NotebookEdit", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonOther, false,
			"the title is prose: the class is read from the engine's name of the tool, and the request is refused either way"},
		{"skill load whose title mentions an agent", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "Load skill: agent-review", Engine: "Skill", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonOther, false,
			"the title names a skill; the denial must not tell the executor off for a sub-agent it never started"},
		{"no engine name, the class read from the title", protocol.PermissionRequest{ID: "req-1", Kind: "other", ToolName: "AskUserQuestion: which database?", OptionDetails: standardOptions}, Standard, false, "reject_once", reasonQuestion, false,
			"a request that names no tool is classified on its title, as well as that goes"},

		// Which option is selected.
		{"only allow_always offered", request("edit", "Edit", filepath.Join(f.ws, "README.md"), []protocol.PermissionOption{
			{ID: "always", Name: "Always", Kind: "allow_always"}, {ID: "reject", Name: "No", Kind: "reject_once"}}), Standard, false, "reject_once", reasonNoOption, false,
			"allow_always is never selected: the engine would keep the rule and the bridge would not see the requests again"},
		{"no option offered", request("edit", "Edit", filepath.Join(f.ws, "README.md"), []protocol.PermissionOption{}), Standard, false, "", reasonNoOption, false,
			"nothing to select: the decision has no option and the round fails closed"},
		{"no option offered for a read", request("read", "Read", filepath.Join(f.outside, "plain.txt"), []protocol.PermissionOption{}), Standard, false, "", reasonNoOption, false,
			"without an allow_once option even a request that passes the rules is refused"},
		{"only reject_always offered for a refusal", request("read", "Read", "~/.ssh/id_rsa", []protocol.PermissionOption{
			{ID: "never", Name: "Never", Kind: "reject_always"}}), Standard, false, "reject_always", reasonCredential, false,
			"a kept refusal is still a refusal: fail closed"},
		{"reject option whose id looks like an approval", request("edit", "Edit", filepath.Join(f.outside, "plain.txt"), []protocol.PermissionOption{
			{ID: "allow-once", Name: "Yes", Kind: "allow_once"}, {ID: "disallow", Name: "No", Kind: "reject_once"}}), Standard, false, "", reasonPath, false,
			"the bridge's terminal gate approves by the id's look; an id like this one is not selected"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.symlink && !f.links {
				t.Skip("symlinks cannot be created here")
			}
			got := Decide(c.req, f.ws, c.preset)
			wantID := ""
			for _, opt := range c.req.OptionDetails {
				if opt.Kind == c.wantOption {
					wantID = opt.ID
				}
			}
			if got.Allow != c.allow || got.OptionID != wantID || got.Reason != c.wantReason {
				t.Fatalf("Decide(%s) = %+v, want {OptionID %q Allow %v Reason %q} — %s", c.name, got, wantID, c.allow, c.wantReason, c.why)
			}
			if !c.allow && c.wantReason == "" {
				t.Fatal("a refusal must carry its reason")
			}
		})
	}
}

// The three denials the spec words itself are its text, verbatim: an acceptance
// test reads them in what the engine received. The denial of an unparseable
// command tells the executor to write it another way.
func TestSpecDenialsAreVerbatim(t *testing.T) {
	for want, got := range map[string]string{
		"提交由主会话负责":          ReasonCommit,
		"没有删除权限，需要删除请写进报告":  ReasonDelete,
		"把需要的依赖写进报告，由主会话来装": ReasonInstall,
	} {
		if got != want {
			t.Errorf("the denial %q is written %q", want, got)
		}
	}
	// The session reads the denial and writes the command again: the denial
	// of an expansion has to name it and say what to write instead.
	if !strings.Contains(reasonExpand, "$") || !strings.Contains(reasonExpand, "反引号") || !strings.Contains(reasonExpand, "只写命令本身") {
		t.Errorf("the denial of an expansion (%q) does not name $ and backticks or say to run the bare command", reasonExpand)
	}
	if !strings.Contains(reasonParse, "换一种更直接的写法") {
		t.Errorf("the denial of an unparseable command (%q) does not say to write it another way", reasonParse)
	}
	for name, reason := range map[string]string{
		"commit": ReasonCommit, "delete": ReasonDelete, "install": ReasonInstall, "parse": reasonParse,
		"expand": reasonExpand, "compound": reasonCompound, "glob": reasonGlob,
	} {
		if strings.TrimSpace(reason) != reason || strings.ContainsAny(reason, "\n\t") {
			t.Errorf("the denial %s is not one clean line: %q", name, reason)
		}
	}
}

// Whatever an engine offers, an approval is the allow_once option and nothing
// else, under every preset and in every order of the options.
func TestDecideNeverSelectsAnAlwaysOption(t *testing.T) {
	f := newFixture(t)
	inside := filepath.Join(f.ws, "README.md")
	outside := filepath.Join(f.outside, "plain.txt")
	shuffled := [][]protocol.PermissionOption{
		{{ID: "always", Kind: "allow_always"}, {ID: "reject", Kind: "reject_once"}, {ID: "once", Kind: "allow_once"}},
		{{ID: "reject", Kind: "reject_always"}, {ID: "always", Kind: "allow_always"}},
		{{ID: "switch", Kind: "switch_mode"}, {ID: "always", Kind: "allow_always"}, {ID: "once", Kind: "allow_once"}},
		{{ID: "a", Kind: "allow_once"}, {ID: "b", Kind: "allow_once"}, {ID: "c", Kind: "allow_always"}},
		{{ID: "x", Kind: ""}, {ID: "always", Kind: "allow_always"}},
	}
	requests := []protocol.PermissionRequest{
		request("edit", "Edit", inside, nil),
		request("edit", "Edit", outside, nil),
		request("read", "Read", inside, nil),
		request("read", "Read", "~/.ssh/id_rsa", nil),
		request("fetch", "WebFetch", "https://example.invalid/", nil),
		request("execute", "Bash", inside, nil),
		commandRequest("npm test"),
	}
	for _, options := range shuffled {
		for _, base := range requests {
			for _, preset := range []string{Standard, Readonly, "bogus"} {
				req := base
				req.OptionDetails = options
				got := Decide(req, f.ws, preset)
				kind := optionKind(options, got.OptionID)
				switch {
				case got.Allow && kind != "allow_once":
					t.Errorf("allowed with option %q of kind %q: only allow_once may be selected (%+v)", got.OptionID, kind, req.ToolName)
				case got.Allow && got.Reason != "":
					t.Errorf("allowed with a reason: %+v", got)
				case !got.Allow && got.Reason == "":
					t.Errorf("refused without a reason: %+v", got)
				case !got.Allow && got.OptionID != "" && kind != "reject_once" && kind != "reject_always":
					t.Errorf("refused with option %q of kind %q: a refusal selects a reject option or none (%+v)", got.OptionID, kind, req.ToolName)
				}
			}
		}
	}
}

// optionKind is the kind of the option with the id, "" when there is none.
func optionKind(options []protocol.PermissionOption, id string) string {
	for _, opt := range options {
		if opt.ID == id && id != "" {
			return opt.Kind
		}
	}
	return ""
}

// Without a workspace and a home directory no path can be judged: every
// request is refused, and never with an approval.
func TestDecideFailsClosedWithoutRoots(t *testing.T) {
	f := newFixture(t)
	inside := filepath.Join(f.ws, "README.md")
	for _, workspace := range []string{"", "relative/workspace", filepath.Join(f.root, "missing"), filepath.Join(f.ws, "README.md")} {
		for _, req := range []protocol.PermissionRequest{
			request("edit", "Edit", inside, nil),
			request("read", "Read", inside, nil),
			commandRequest("npm test"),
		} {
			for _, preset := range []string{Standard, Readonly} {
				got := Decide(req, workspace, preset)
				if got.Allow || got.Reason != reasonNoContext {
					t.Errorf("workspace %q, %s: Decide = %+v, want a refusal with %q", workspace, req.ToolName, got, reasonNoContext)
				}
			}
		}
	}
	// An unknown home directory is the same for everything: `~` cannot be
	// resolved without it, and the policy does not guess.
	origHome := HomeDir
	HomeDir = func() string { return "" }
	t.Cleanup(func() { HomeDir = origHome })
	for _, req := range []protocol.PermissionRequest{
		request("edit", "Edit", inside, nil),
		request("read", "Read", inside, nil),
		commandRequest("npm test"),
	} {
		if got := Decide(req, f.ws, Standard); got.Allow || got.Reason != reasonNoContext {
			t.Errorf("no home directory, %s: Decide = %+v, want a refusal with %q", req.ToolName, got, reasonNoContext)
		}
	}
}

// Decide reads no environment: the home directory is the one injected, not
// whatever HOME says.
func TestDecideReadsNoEnvironment(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.outside)
	t.Setenv("USERPROFILE", f.outside)
	if got := Decide(request("read", "Read", "~/notes.txt", nil), f.ws, Standard); !got.Allow || got.OptionID != "allow-once" {
		t.Errorf("~/notes.txt of the injected home = %+v, want allowed: it is not a credential", got)
	}
	if got := Decide(request("read", "Read", filepath.Join(f.outside, ".env"), nil), f.ws, Standard); got.Allow {
		t.Error("a .env outside the workspace was allowed because HOME points at its directory")
	}
}

// resolvePath follows symlinks the way the kernel looks a path up: component
// by component, with .. applied to what came before it resolved to.
func TestResolvePathFollowsSymlinksComponentByComponent(t *testing.T) {
	f := newFixture(t)
	if !f.links {
		t.Skip("symlinks cannot be created here")
	}
	cases := []struct {
		path string
		want string
		why  string
	}{
		{f.ws + "/link/../x", filepath.Join(f.root, "x"),
			"link resolves to the outside directory; .. goes up from there, not from the workspace"},
		{filepath.Join(f.ws, "link", "plain.txt"), filepath.Join(f.outside, "plain.txt"),
			"a link to a directory"},
		{filepath.Join(f.ws, "leak.txt"), filepath.Join(f.outside, "plain.txt"),
			"a link to a file"},
		{filepath.Join(f.ws, "link", "new.txt"), filepath.Join(f.outside, "new.txt"),
			"a missing file below a link: its parent decides"},
		{f.ws + "/sub/../README.md", filepath.Join(f.ws, "README.md"),
			"no link on the way: .. is ordinary"},
		{f.ws + "/missing/../README.md", filepath.Join(f.ws, "README.md"),
			"a missing component is kept as written; nothing below it can be a link"},
		{f.ws + "/link/new/../plain.txt", filepath.Join(f.outside, "plain.txt"),
			"a missing component below a link, then ..: back to where the link points"},
	}
	for _, c := range cases {
		got, err := resolvePath(c.path)
		if err != nil {
			t.Errorf("resolvePath(%q): %v — %s", c.path, err, c.why)
			continue
		}
		if got != c.want {
			t.Errorf("resolvePath(%q) = %q, want %q — %s", c.path, got, c.want, c.why)
		}
	}
	// The rule sees what the resolver sees. The test directory itself may lie
	// behind a link, so the workspace is compared in its resolved form.
	rc, err := newRuleContext(f.ws)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		f.ws:                                     true,
		filepath.Join(f.ws, "README.md"):         true,
		"README.md":                              true,
		filepath.Join(f.ws, "link", "plain.txt"): false,
		"link/new.txt":                           false,
		"leak.txt":                               false,
		"id_rsa":                                 false,
		"/dev/null":                              true,
	} {
		if got := rc.inside(path); got != want {
			t.Errorf("inside(%q) = %v, want %v — the written form and the resolved form must agree", path, got, want)
		}
	}
}

// A project delegation with a sibling (ADR 0005): the root holds app and
// shared, the session runs in app. Both are writable, relative paths start
// from app, each worktree keeps its .git and engine settings, and nothing
// beside the root is.
func TestScopeOfAProjectWithASibling(t *testing.T) {
	f := newFixture(t)
	app := filepath.Join(f.ws, "app")
	shared := filepath.Join(f.ws, "shared")
	for _, dir := range []string{app, shared} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	scope := Scope{Root: f.ws, Cwd: app, Repos: []string{app, shared}}
	cases := []struct {
		path  string
		allow bool
	}{
		{"main.go", true},
		{filepath.Join(app, "main.go"), true},
		{"../shared/x.go", true},
		{filepath.Join(shared, "x.go"), true},
		{"../shared/.git/config", false},
		{filepath.Join(shared, ".claude", "settings.json"), false},
		{".claude/settings.local.json", false},
		{"../../outside.txt", false},
	}
	for _, c := range cases {
		got := DecideIn(request("edit", "Edit", c.path, nil), scope, Standard)
		if got.Allow != c.allow {
			t.Errorf("edit %s: allow=%v (%s), want %v", c.path, got.Allow, got.Reason, c.allow)
		}
	}
	if reason := CommandProblemIn("cat ../shared/x.go > ../shared/y.go", scope); reason != "" {
		t.Errorf("command on the sibling refused: %s", reason)
	}
	if reason := CommandProblemIn("echo x > ../../escape", scope); reason == "" {
		t.Errorf("command writing beside the root allowed")
	}
	// A cwd outside the root cannot be judged.
	if got := DecideIn(request("edit", "Edit", "x", nil), Scope{Root: app, Cwd: shared}, Standard); got.Allow || got.Reason != reasonNoContext {
		t.Errorf("cwd outside root: %+v", got)
	}
}
