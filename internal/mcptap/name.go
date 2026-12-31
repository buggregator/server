package mcptap

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/buggregator/server/v2/internal/mcpwire"
)

// launchers run a package or a script: that names the server, not they. Their
// options that take a value are listed.
var launchers = map[string][]string{
	"npx": {"-p", "--package", "--registry", "--cache", "--prefix", "--userconfig"}, "bunx": {"-p", "--package"},
	"uvx":  {"--from", "--with", "--with-requirements", "--python", "-p", "--index", "--default-index", "--index-url", "-i", "--extra-index-url"},
	"pipx": {"--spec", "--python", "--index-url", "-i"},
	"uv": {"--directory", "--project", "--with", "--with-requirements", "--extra", "--group", "--env-file", "--python", "-p",
		"--index", "--default-index", "--index-url", "-i", "--extra-index-url"},
	"pnpm": {"-C", "--dir"}, "yarn": {"--cwd"}, "bun": {"--cwd"},
	"node": {"-r", "--require", "--import", "--loader", "--env-file"}, "deno": {}, "tsx": {}, "python": {"-W", "-X"}, "python3": {"-W", "-X"},
	"py": {}, "ruby": {"-I", "-r"}, "php": {"-c", "-d"}, "cmd": {}, "env": {"-u"}, "npm": {"--registry", "--cache", "--prefix", "--userconfig"},
}

// alone are the options without a value. After any other that is not listed
// the next word may be its value, a password too, or code.
var alone = regexp.MustCompile(`^(?:--|-[ymquisBEIOSA]|--(?:yes|quiet|silent|verbose|offline|isolated|bun|watch|(?:no|prefer|experimental|enable|allow|trace|inspect)(?:-[\w-]+)?))$`)

// subcommands stand between a launcher and what it runs.
var subcommands = map[string]bool{"run": true, "exec": true, "dlx": true, "x": true, "tool": true}

// placeNames say where a script is, not what it is.
var placeNames = map[string]bool{"index": true, "main": true, "server": true, "cli": true, "app": true, "dist": true, "build": true, "src": true, "bin": true, "lib": true, "out": true, "__main__": true, "": true}

// nameOf names a server by its command: the package npx runs, the folder of
// index.js, else the program. The name is sent also without contents, so a word
// that hide would change, an address or code gives none.
func nameOf(command []string, hide func(string) string) string {
	program := baseName(command[0])
	name := program
	if hide(program) != program {
		name = ""
	}
	if takesValue, ok := launchers[program]; ok {
		if next, rest := firstWord(command[1:], takesValue); next != "" {
			if _, again := launchers[baseName(next)]; again {
				return nameOf(append([]string{next}, rest...), hide)
			}
			code := program == "cmd" && strings.Contains(next, " ")
			if !code && !strings.Contains(next, "://") && hide(next) == next {
				name = wordName(next)
			}
		}
	}
	if name = mcpwire.Name(name); name == "" {
		return "server"
	}
	return name
}

var variable = regexp.MustCompile(`^[A-Za-z_]\w*=`)

// firstWord is the first argument that is no option, and what follows. "" when
// that is not certain.
func firstWord(args, takesValue []string) (string, []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case slices.Contains(takesValue, a):
			i++
		case strings.HasPrefix(a, "-"): // -m too: python -m package
			if !strings.Contains(a, "=") && !alone.MatchString(a) {
				return "", nil
			}
		case strings.HasPrefix(a, "/") && len(a) == 2: // cmd /c
		case variable.MatchString(a): // env NAME=value
		case subcommands[a]:
		default:
			return a, args[i+1:]
		}
	}
	return "", nil
}

func baseName(p string) string {
	p = path.Base(strings.ReplaceAll(p, `\`, "/"))
	low := strings.ToLower(p)
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		low = strings.TrimSuffix(low, ext)
	}
	return low
}

// wordName is @scope/server-files@1.2 as «server-files» and
// /home/me/stock/dist/index.js as «stock».
func wordName(word string) string {
	word = strings.TrimRight(strings.ReplaceAll(word, `\`, "/"), "/")
	dir, base := path.Split(word)
	if at := strings.IndexAny(base, "@="); at > 0 { // a version
		base = base[:at]
	}
	switch ext := path.Ext(base); ext {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".py", ".rb", ".php":
		base = strings.TrimSuffix(base, ext)
	}
	name := base
	for placeNames[strings.ToLower(name)] {
		dir = strings.TrimRight(dir, "/")
		if dir == "" || dir == "." || strings.HasSuffix(dir, "..") {
			return base
		}
		name = path.Base(dir)
		dir = path.Dir(dir)
	}
	return name
}
