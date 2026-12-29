package guard

import (
	"regexp"
	"slices"
	"strings"

	"github.com/itmisx/hopgate/internal/access"
)

// rule judges a command by its arguments.
type rule func(args []word, depth int) access.Level

var rules = map[string]rule{}

func always(l access.Level) rule { return func([]word, int) access.Level { return l } }

func has(args []word, f func(s string) bool) bool {
	return slices.ContainsFunc(args, func(w word) bool { return f(w.text) })
}

// option finds options in any of the usual forms: letters may be joined, long
// ones may have a value.
func option(args []word, letters string, long ...string) bool {
	return has(args, func(s string) bool {
		if strings.HasPrefix(s, "--") {
			name, _, _ := strings.Cut(s, "=")
			return slices.Contains(long, name)
		}
		return len(s) > 1 && s[0] == '-' && (strings.ContainsAny(s[1:], letters) || slices.Contains(long, s))
	})
}

// operands are the arguments that are no options.
func operands(args []word) (out []string) {
	for _, a := range args {
		if !strings.HasPrefix(a.text, "-") || a.text == "-" {
			out = append(out, a.text)
		}
	}
	return out
}

// unless is Read, or l with one of the options.
func unless(l access.Level, letters string, long ...string) rule {
	return func(args []word, _ int) access.Level {
		if option(args, letters, long...) {
			return l
		}
		return access.Read
	}
}

// before a verb may come options with a value and words that group others.
var (
	verbOptions = strings.Fields("-n --namespace -f --file -p --project-name --project-directory --profile --context --kubeconfig --cluster --user -H --host -s --server --token -c --config --root -M --machine --prefix --registry")
	verbGroups  = strings.Fields("compose container image volume network system builder buildx context manifest config auth rollout repo cache env pod service stack node secret module")
)

// verbs is for commands like "systemctl status x". Verbs that are not listed
// are changes.
func verbs(read, remove string) rule {
	r, d := strings.Fields(read), strings.Fields(remove)
	return func(args []word, _ int) access.Level {
		if len(args) == 0 {
			return access.Read
		}
		for i := 0; i < len(args); i++ {
			switch s := args[i].text; {
			case args[i].hidden:
				return access.Unclear
			case len(args) == 1 && (s == "--help" || s == "-h" || s == "--version"):
				return access.Read
			case slices.Contains(d, s):
				return access.Delete
			case slices.Contains(r, s):
				return access.Read
			case slices.Contains(verbOptions, s):
				i++
			case strings.HasPrefix(s, "-"), slices.Contains(verbGroups, s):
			default:
				return access.Write
			}
		}
		return access.Write
	}
}

// wraps is for commands that run another one, given after their own options.
// valued are the options with a value, skip how many operands come first, and
// alone is what the command does without another one.
func wraps(valued string, skip int, alone access.Level) rule {
	v := strings.Fields(valued)
	return func(args []word, depth int) access.Level {
		if depth > maxDepth {
			return access.Unclear
		}
		left := skip
		for i := 0; i < len(args); i++ {
			s := args[i].text
			switch {
			case s == "--" && !args[i].quoted:
				if left == 0 {
					return command(args[i+1:], false, depth+1)
				}
			case strings.HasPrefix(s, "-") && len(s) > 1:
				if slices.Contains(v, s) {
					i++
				}
			case assignment.MatchString(s):
			case left > 0:
				left--
			default:
				return command(args[i:], false, depth+1)
			}
		}
		return alone
	}
}

// inside is for "docker exec x command" and the like: from the word verb on,
// what follows is judged by then, everything before by other.
func inside(verb string, then, other rule) rule {
	return func(args []word, depth int) access.Level {
		if ops := operands(args); len(ops) > 0 && slices.Contains(ops, verb) {
			i := slices.IndexFunc(args, func(w word) bool { return w.text == verb })
			if !slices.ContainsFunc(args[:i], func(w word) bool { return slices.Contains([]string{"run", "rm", "create"}, w.text) }) {
				return then(args[i+1:], depth)
			}
		}
		return other(args, depth)
	}
}

var (
	sqlRemoves    = regexp.MustCompile(`(?i)\b(drop|delete|truncate|flushall|flushdb|unlink|del|purge|remove\w*|deletemany|deleteone)\b`)
	scriptRemoves = regexp.MustCompile(`(?i)\b(remove|unlink\w*|rmtree|rmdir|rm|rmSync|remove_dir_all|system|popen|exec\w*|subprocess|spawn\w*)\b`)
	awkRuns       = regexp.MustCompile(`system\s*\(|\|&?\s*("|getline)|"\s*\||printf?[^;}]*[^|]\|\s*\w`)
	awkWrites     = regexp.MustCompile(`printf?[^;}]*>`)
	sedRuns       = regexp.MustCompile(`(^|[;{}\n/\d$!])\s*e(\s|$)|/[gip\d]*e[gip\d]*$`)
	sedWrites     = regexp.MustCompile(`(^|[;{}\n/\d$!])\s*[wW]\s|/[gip\d]*w\s`)
)

// client is for programs that take statements, like mysql -e.
func client(args []word, _ int) access.Level {
	if len(args) == 1 && (args[0].text == "--version" || args[0].text == "--help") {
		return access.Read
	}
	if has(args, sqlRemoves.MatchString) {
		return access.Unclear
	}
	return access.Write
}

func interpreter(args []word, _ int) access.Level {
	if len(args) == 1 && slices.Contains([]string{"--version", "-V", "-v", "-version", "version", "--help"}, args[0].text) {
		return access.Read
	}
	if option(args, "ceEr") && has(args, scriptRemoves.MatchString) {
		return access.Unclear
	}
	return access.Write
}

func init() {
	for _, n := range strings.Fields(`
		ls ll la l dir vdir cat tac head tail less more most zless zmore zcat bzcat xzcat zstdcat bat grep egrep fgrep zgrep rg ag ack wc nl od
		hexdump strings file stat du df pwd cd pushd popd dirs echo printf true false test [ [[ : sleep wait jobs fg bg which whereis type whatis
		apropos man info help id whoami who w users groups last lastlog lastb uptime cal ncal uname arch nproc free vmstat iostat mpstat
		pidstat sar ps pstree pgrep pidof top htop btop atop iotop nethogs iftop lsof netstat ss ping ping6 traceroute traceroute6 tracepath
		mtr dig nslookup host whois getent locale lsblk blkid lscpu lsmem lspci lsusb lsmod modinfo dmesg cut tr column paste join comm diff
		cmp sdiff colordiff md5sum sha1sum sha224sum sha256sum sha384sum sha512sum cksum b2sum base64 base32 rev fold fmt expand seq factor bc
		dc expr tput clear reset exit logout return break continue basename dirname realpath readlink getfacl lsattr ldd nm objdump readelf
		size tree export set shopt declare typeset local readonly unset read let shift ulimit umask printenv locate finger look jq iconv
		numfmt tsort zipinfo getconf tty stdbuf nvidia-smi sestatus getenforce rpcinfo showmount findmnt mountpoint numastat perf-stat
		unalias complete compgen for case select function in`) {
		rules[n] = always(access.Read)
	}
	for _, n := range strings.Fields(`rm rmdir unlink shred wipe srm truncate userdel groupdel deluser delgroup lvremove vgremove pvremove wipefs
		dropdb dropuser ipcrm srmdir tmpwatch tmpreaper trash trash-put drop delete flushall flushdb`) {
		rules[n] = always(access.Delete)
	}
	// They take over the screen or hide what is run in them.
	for _, n := range strings.Fields("tmux screen byobu script expect socat stty fdisk gdisk sfdisk parted at batch") {
		rules[n] = always(access.Unclear)
	}

	rules["alias"] = func(args []word, depth int) (does access.Level) {
		for _, a := range args {
			if _, to, ok := strings.Cut(a.text, "="); ok {
				does |= run(to, depth)
			}
		}
		return does
	}
	rules["trap"] = func(args []word, depth int) access.Level {
		if len(args) == 0 || args[0].text == "-" || args[0].text == "-l" || args[0].text == "-p" {
			return access.Read
		}
		return run(args[0].text, depth)
	}
	rules["bind"] = func(args []word, _ int) access.Level {
		if len(operands(args)) > 0 || option(args, "xf") {
			return access.Unclear
		}
		return access.Read
	}
	rules["fc"] = func(args []word, _ int) access.Level { // runs commands from the history
		if option(args, "l") {
			return access.Read
		}
		return access.Unclear
	}
	rules["yes"], rules["no"], rules["y"], rules["n"], rules["q"] = always(access.Read), always(access.Read), always(access.Read), always(access.Read), always(access.Read) // answers
	rules["xxd"] = unless(access.Write, "r")
	rules["date"] = unless(access.Write, "s", "--set")
	rules["sort"] = unless(access.Write, "o", "--output")
	rules["uniq"] = func(args []word, _ int) access.Level {
		if len(operands(args)) > 1 {
			return access.Write
		}
		return access.Read
	}
	rules["hostname"] = func(args []word, _ int) access.Level {
		if len(operands(args)) > 0 || option(args, "F", "--file") {
			return access.Write
		}
		return access.Read
	}
	rules["history"] = unless(access.Delete, "cd")
	rules["yq"] = unless(access.Write, "i", "--inplace")
	rules["journalctl"] = func(args []word, _ int) access.Level {
		if has(args, func(s string) bool { return strings.HasPrefix(s, "--vacuum") }) {
			return access.Delete
		}
		if option(args, "", "--rotate", "--flush", "--sync", "--setup-keys", "--update-catalog") {
			return access.Write
		}
		return access.Read
	}
	rules["tee"] = func(args []word, _ int) access.Level {
		for _, o := range operands(args) {
			if o != "/dev/null" && o != "/dev/tty" {
				return access.Write
			}
		}
		return access.Read
	}
	rules["sed"] = func(args []word, _ int) access.Level {
		if has(args, sedRuns.MatchString) {
			return access.Unclear
		}
		if option(args, "is", "--in-place") || has(args, sedWrites.MatchString) {
			return access.Write
		}
		return access.Read
	}
	awk := func(args []word, _ int) access.Level {
		switch {
		case has(args, awkRuns.MatchString), option(args, "f", "--file"):
			return access.Unclear
		case has(args, awkWrites.MatchString), has(args, func(s string) bool { return s == "inplace" }):
			return access.Write
		}
		return access.Read
	}
	rules["awk"], rules["gawk"], rules["mawk"], rules["nawk"] = awk, awk, awk, awk
	rules["find"] = func(args []word, depth int) (does access.Level) {
		if depth > maxDepth {
			return access.Unclear
		}
		for i := 0; i < len(args); i++ {
			switch args[i].text {
			case "-delete":
				does |= access.Delete
			case "-exec", "-execdir", "-ok", "-okdir":
				// Each argument is looked at only once, however many of these there are.
				start := i + 1
				for i++; i < len(args) && args[i].text != ";" && (args[i].text != "+" || args[i-1].text != "{}"); i++ {
				}
				does |= command(args[start:min(i, len(args))], false, depth+1)
			case "-fprint", "-fprintf", "-fls", "-fprint0":
				does |= access.Write
			}
		}
		return does
	}
	rules["tar"] = func(args []word, _ int) access.Level {
		if option(args, "", "--remove-files", "--delete") {
			return access.Unclear
		}
		if len(args) > 0 && (option(args, "", "--list") || strings.Contains(args[0].text, "t") && !strings.HasPrefix(args[0].text, "--") && !strings.ContainsAny(args[0].text, "cxru")) {
			return access.Read
		}
		return access.Write
	}
	rules["unzip"] = func(args []word, _ int) access.Level {
		if option(args, "lvtpZ") {
			return access.Read
		}
		return access.Write
	}
	rules["rsync"] = func(args []word, _ int) access.Level {
		if has(args, func(s string) bool { return strings.HasPrefix(s, "--del") || s == "--remove-source-files" }) {
			return access.Unclear
		}
		return access.Write
	}
	rules["mv"] = func(args []word, _ int) access.Level {
		if ops := operands(args); len(ops) > 0 && ops[len(ops)-1] == "/dev/null" {
			return access.Unclear
		}
		return access.Write
	}
	rules["dd"] = func(args []word, _ int) access.Level {
		if has(args, func(s string) bool { return strings.HasPrefix(s, "of=/dev/") && s != "of=/dev/null" }) {
			return access.Unclear
		}
		if has(args, func(s string) bool { return strings.HasPrefix(s, "of=") && s != "of=/dev/null" }) {
			return access.Write
		}
		return access.Read
	}
	rules["curl"] = func(args []word, _ int) access.Level {
		for i, a := range args {
			method := ""
			if (a.text == "-X" || a.text == "--request") && i+1 < len(args) {
				method = args[i+1].text
			} else if m, ok := strings.CutPrefix(a.text, "--request="); ok {
				method = m
			} else if m, ok := strings.CutPrefix(a.text, "-X"); ok {
				method = m
			}
			switch strings.ToUpper(method) {
			case "", "GET", "HEAD", "OPTIONS":
			case "DELETE":
				return access.Delete
			default:
				return access.Write
			}
		}
		rest := slices.DeleteFunc(slices.Clone(args), func(w word) bool { return strings.HasPrefix(w.text, "-X") })
		if option(args, "", "--data", "--data-raw", "--data-binary", "--data-urlencode", "--json", "--form", "--upload-file", "--output", "--remote-name", "--config", "--output-dir", "--dump-header", "--cookie-jar") ||
			option(rest, "dFToOKDc") && !has(args, func(s string) bool { return s == "/dev/null" }) {
			return access.Write
		}
		return access.Read
	}
	rules["wget"] = func(args []word, _ int) access.Level {
		if option(args, "", "--spider") || has(args, func(s string) bool { return s == "-O-" || s == "-qO-" }) || option(args, "O") && has(args, func(s string) bool { return s == "-" || s == "/dev/null" }) {
			return access.Read
		}
		return access.Write
	}
	rules["ip"] = func(args []word, depth int) access.Level {
		does := access.Read
		for _, o := range operands(args) {
			switch o {
			case "del", "delete", "flush":
				return access.Delete
			case "add", "set", "change", "replace", "append", "up", "down", "restore":
				does = access.Write
			case "exec":
				return access.Write
			}
		}
		return does
	}
	rules["ifconfig"] = func(args []word, _ int) access.Level {
		if len(operands(args)) > 1 {
			return access.Write
		}
		return access.Read
	}
	rules["route"], rules["arp"] = func(args []word, _ int) access.Level {
		if ops := operands(args); len(ops) > 0 && ops[0] == "del" {
			return access.Delete
		} else if len(ops) > 0 {
			return access.Write
		}
		return access.Read
	}, func(args []word, _ int) access.Level {
		if option(args, "d") {
			return access.Delete
		} else if option(args, "sf") {
			return access.Write
		}
		return access.Read
	}
	iptables := func(args []word, _ int) access.Level {
		switch {
		case option(args, "FDX", "--flush", "--delete", "--delete-chain"):
			return access.Delete
		case option(args, "AIRPNZE", "--append", "--insert", "--replace", "--policy", "--new-chain", "--zero", "--rename-chain"):
			return access.Write
		}
		return access.Read
	}
	rules["iptables"], rules["ip6tables"] = iptables, iptables
	rules["nft"] = verbs("list", "delete flush destroy reset")
	rules["firewall-cmd"] = func(args []word, _ int) access.Level {
		if has(args, func(s string) bool { return strings.HasPrefix(s, "--remove") || strings.HasPrefix(s, "--delete") }) {
			return access.Delete
		}
		if len(args) > 0 && !has(args, func(s string) bool {
			return !strings.HasPrefix(s, "--list") && !strings.HasPrefix(s, "--get") && !strings.HasPrefix(s, "--query") && !strings.HasPrefix(s, "--zone") && s != "--state"
		}) {
			return access.Read
		}
		return access.Write
	}
	rules["mount"] = func(args []word, _ int) access.Level {
		if len(operands(args)) > 0 || option(args, "a") {
			return access.Write
		}
		return access.Read
	}
	rules["crontab"] = func(args []word, _ int) access.Level {
		switch {
		case option(args, "r"):
			return access.Delete
		case option(args, "l"):
			return access.Read
		}
		return access.Write
	}
	rules["sysctl"] = func(args []word, _ int) access.Level {
		if option(args, "wp", "--write", "--load", "--system") || has(args, func(s string) bool { return strings.Contains(s, "=") }) {
			return access.Write
		}
		return access.Read
	}

	rules["systemctl"] = verbs("status show cat list-units list-unit-files list-timers list-sockets list-jobs list-dependencies list-machines is-active is-enabled is-failed is-system-running get-default show-environment help", "")
	rules["service"] = func(args []word, _ int) access.Level {
		if len(args) == 2 && args[1].text == "status" || len(args) == 1 && args[0].text == "--status-all" {
			return access.Read
		}
		return access.Write
	}
	rules["timedatectl"], rules["hostnamectl"], rules["localectl"] = verbs("status show list-timezones", ""), verbs("status", ""), verbs("status list-locales list-keymaps", "")
	rules["loginctl"] = verbs("list-sessions list-users list-seats session-status user-status show-session show-user", "")
	rules["supervisorctl"] = verbs("status tail avail", "remove clear")
	rules["pm2"] = verbs("list ls status show describe logs monit prettylist jlist info", "delete del kill flush")
	rules["nginx"] = func(args []word, _ int) access.Level {
		if len(args) > 0 && !has(args, func(s string) bool { return !slices.Contains([]string{"-t", "-T", "-v", "-V", "-q", "-h"}, s) }) {
			return access.Read
		}
		return access.Write
	}
	rules["git"] = func(args []word, _ int) access.Level {
		ops := operands(args)
		if len(ops) == 0 {
			return access.Read
		}
		if i := slices.IndexFunc(args, func(w word) bool { return w.text == "-C" || w.text == "-c" }); i >= 0 && len(ops) > 1 {
			ops = ops[1:]
		}
		more := func(s ...string) bool { return len(ops) > 1 && slices.Contains(s, ops[1]) }
		switch ops[0] {
		case "status", "log", "diff", "show", "blame", "describe", "rev-parse", "rev-list", "ls-files", "ls-tree", "ls-remote", "grep", "shortlog", "cat-file", "whatchanged", "help", "version", "show-ref", "merge-base", "name-rev", "count-objects", "check-ignore":
			return access.Read
		case "clean", "rm", "prune", "gc", "filter-branch", "filter-repo":
			return access.Delete
		case "reset", "checkout", "restore", "switch":
			if option(args, "f", "--hard", "--force") || ops[0] == "restore" {
				return access.Unclear
			}
		case "push":
			if option(args, "fd", "--force", "--force-with-lease", "--delete", "--mirror", "--prune") {
				return access.Unclear
			}
		case "branch", "tag":
			if option(args, "dD", "--delete") {
				return access.Delete
			}
			if len(ops) == 1 || option(args, "l", "--list", "--contains", "--merged", "--no-merged") {
				return access.Read
			}
		case "stash", "worktree", "remote", "reflog", "notes", "submodule", "config", "bisect":
			if more("drop", "clear", "remove", "rm", "prune", "delete", "expire", "deinit") || option(args, "", "--unset", "--unset-all", "--remove-section") {
				return access.Delete
			}
			if more("list", "show", "get-url", "status", "log") || len(ops) == 1 && ops[0] != "stash" || option(args, "l", "--list", "--get", "--get-all") {
				return access.Read
			}
		}
		return access.Write
	}
	rules["svn"] = verbs("status st log info diff cat list ls blame", "delete del remove rm")

	docker := inside("exec", wraps("-e --env -u --user -w --workdir --env-file --detach-keys --index", 1, access.Write),
		verbs("ps images logs inspect stats top version info port diff events search history ls df", "rm rmi prune down remove"))
	rules["docker"], rules["podman"], rules["nerdctl"], rules["docker-compose"], rules["podman-compose"] = docker, docker, docker, docker, docker
	rules["crictl"] = inside("exec", wraps("--timeout", 1, access.Write), verbs("ps pods images logs inspect inspecti inspectp stats statsp version info", "rm rmi rmp"))
	// kubectl takes the command after --, or right after the Pod.
	kube := inside("exec", func(args []word, depth int) access.Level {
		if i := slices.IndexFunc(args, func(w word) bool { return w.text == "--" }); i >= 0 {
			if i+1 == len(args) {
				return access.Write
			}
			return command(args[i+1:], false, depth+1)
		}
		return wraps("-n --namespace -c --container --context", 1, access.Write)(args, depth)
	}, verbs("get describe logs top version explain api-resources api-versions cluster-info diff wait can-i whoami view current-context get-contexts get-clusters get-users history status options",
		"delete drain delete-context delete-cluster delete-user prune"))
	rules["kubectl"], rules["oc"], rules["k"], rules["kubectl.exe"] = kube, kube, kube, kube
	rules["k3s"] = wraps("", 0, access.Write)
	rules["helm"] = verbs("list ls status get history hist show search env version template lint verify", "uninstall delete del un")

	packages := verbs("list search info show view outdated policy depends rdepends why ls check-update repolist provides whatprovides madison query deps freeze",
		"remove purge erase uninstall autoremove autoclean clean del rm prune unlink")
	for _, n := range strings.Fields("apt apt-get apt-cache aptitude yum dnf microdnf zypper apk brew pip pip3 npm pnpm yarn gem cargo conda snap flatpak") {
		rules[n] = packages
	}
	rules["dpkg"] = func(args []word, _ int) access.Level {
		if option(args, "rP", "--remove", "--purge") {
			return access.Delete
		}
		if option(args, "lLsS", "--list", "--listfiles", "--status", "--search", "--get-selections", "--print-architecture") {
			return access.Read
		}
		return access.Write
	}
	rules["rpm"] = func(args []word, _ int) access.Level {
		if option(args, "e", "--erase") {
			return access.Delete
		}
		if option(args, "qV", "--query", "--verify") {
			return access.Read
		}
		return access.Write
	}
	rules["pacman"] = func(args []word, _ int) access.Level {
		if option(args, "R", "--remove") {
			return access.Delete
		}
		if option(args, "Q", "--query") {
			return access.Read
		}
		return access.Write
	}

	for _, n := range strings.Fields("mysql mariadb mysqladmin mycli psql pgcli sqlite3 redis-cli mongo mongosh clickhouse-client etcdctl sqlplus influx cqlsh") {
		rules[n] = client
	}
	for _, n := range strings.Fields("python python2 python3 perl ruby node nodejs php lua deno bun") {
		rules[n] = interpreter
	}
	rules["java"], rules["go"] = verbs("-version --version version", ""), verbs("version env list doc vet", "clean")

	sudo := wraps("-u -iu -su -nu -Eu --user -g --group -C --close-from -h --host -p --prompt -T --command-timeout -U --other-user -r --role -t --type -D --chdir", 0, access.Write)
	rules["sudo"] = func(args []word, depth int) access.Level {
		switch {
		case len(args) == 1 && slices.Contains([]string{"-l", "-v", "-k", "-K", "-V", "-h"}, args[0].text):
			return access.Read
		case len(args) > 0 && (args[0].text == "-e" || args[0].text == "--edit"):
			return access.Write
		}
		return sudo(args, depth)
	}
	rules["doas"] = wraps("-u -C", 0, access.Write)
	rules["su"] = func(args []word, depth int) access.Level {
		if i := slices.IndexFunc(args, func(w word) bool { return w.text == "-c" || w.text == "--command" || w.text == "-lc" }); i >= 0 {
			if i+1 == len(args) || args[i+1].hidden {
				return access.Unclear
			}
			return run(args[i+1].text, depth) | access.Write
		}
		return access.Write
	}
	rules["runuser"] = rules["su"]
	rules["env"] = wraps("-u --unset -C --chdir -S", 0, access.Read)
	rules["command"], rules["builtin"], rules["exec"] = func(args []word, depth int) access.Level {
		if option(args[:min(len(args), 1)], "vV") {
			return access.Read
		}
		return command(args, false, depth+1)
	}, wraps("", 0, access.Read), wraps("-a", 0, access.Read)
	rules["nohup"], rules["setsid"], rules["caffeinate"] = wraps("", 0, access.Write), wraps("", 0, access.Write), wraps("-t", 0, access.Read)
	rules["nice"], rules["ionice"] = wraps("-n --adjustment", 0, access.Read), wraps("-c -n -p --class --classdata --pid", 0, access.Read)
	rules["time"] = wraps("-f -o --format --output", 0, access.Read)
	rules["timeout"] = wraps("-k --kill-after -s --signal", 1, access.Read)
	rules["strace"], rules["ltrace"] = wraps("-e -o -p -s -u -P", 0, access.Read), wraps("-e -o -p -s -u", 0, access.Read)
	rules["stdbuf"] = wraps("-i -o -e", 0, access.Read)
	rules["chroot"] = wraps("", 1, access.Write)
	rules["nsenter"] = wraps("-t --target -S -G", 0, access.Write)
	rules["busybox"], rules["toybox"] = wraps("", 0, access.Read), wraps("", 0, access.Read)
	rules["xargs"] = wraps("-n -I -P -L -d -E -s -a --max-args --max-procs --delimiter --arg-file --replace", 0, access.Read)
	rules["parallel"] = func(args []word, depth int) access.Level {
		return wraps("-j --jobs -n -a", 0, access.Unclear)(args, depth) | access.Write
	}
	rules["watch"] = func(args []word, depth int) access.Level {
		var line []string
		for i := 0; i < len(args); i++ {
			if s := args[i].text; len(line) == 0 && (s == "-n" || s == "--interval") {
				i++
			} else if len(line) > 0 || !strings.HasPrefix(s, "-") {
				if args[i].hidden {
					return access.Unclear
				}
				line = append(line, s)
			}
		}
		return run(strings.Join(line, " "), depth)
	}
	rules["eval"] = func(args []word, depth int) access.Level {
		var line []string
		for _, a := range args {
			if a.hidden {
				return access.Unclear
			}
			line = append(line, a.text)
		}
		return run(strings.Join(line, " "), depth)
	}
	rules["ssh"] = func(args []word, depth int) access.Level {
		valued := strings.Fields("-b -c -D -E -e -F -I -i -J -L -l -m -O -o -p -Q -R -S -W -w")
		host := false
		for i := 0; i < len(args); i++ {
			s := args[i].text
			switch {
			case s == "-V":
				return access.Read
			case slices.Contains(valued, s):
				i++
			case strings.HasPrefix(s, "-"):
			case !host:
				host = true
			default:
				var line []string
				for _, a := range args[i:] {
					if a.hidden {
						return access.Unclear
					}
					line = append(line, a.text)
				}
				return run(strings.Join(line, " "), depth) | access.Write
			}
		}
		return access.Write
	}
}
