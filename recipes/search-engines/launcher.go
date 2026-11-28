package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func main() {
	if err := run(); err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) {
			os.Exit(status.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	engine := strings.TrimSuffix(filepath.Base(executable), ".exe")
	home := filepath.Dir(filepath.Dir(executable))
	java := filepath.Join(home, "jdk", "bin", "java.exe")
	config := filepath.Join(home, "config")
	args := os.Args[1:]
	data := os.Getenv("QUASIDOCK_SEARCH_DATA")
	temp := os.TempDir()

	// The upstream version and help commands can run against the image defaults.
	info := len(args) == 1 && (args[0] == "--version" || args[0] == "-V" || args[0] == "--help" || args[0] == "-h")
	if !info {
		port := os.Getenv("QUASIDOCK_SEARCH_PORT")
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 || !filepath.IsAbs(data) {
			return fmt.Errorf("%s requires a Quasidock data directory and HTTP listen port", engine)
		}
		temp = filepath.Join(data, "tmp")
		logs := filepath.Join(data, "logs")
		index := filepath.Join(data, "index")
		for _, dir := range []string{temp, logs, index} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
		}
		writableConfig := filepath.Join(data, "config")
		if err := seedConfig(config, writableConfig); err != nil {
			return err
		}
		config = writableConfig

		settings := []string{
			"discovery.type=single-node", "network.host=127.0.0.1", "http.port=" + port,
			"transport.port=0", "path.logs=" + logs, "path.data=" + index,
		}
		if engine == "elasticsearch" {
			settings = append(settings, "xpack.security.enabled=false", "xpack.security.autoconfiguration.enabled=false")
		}
		for _, setting := range settings {
			args = append(args, "-E", setting)
		}
	}

	env := append(os.Environ(), "JAVA_HOME="+filepath.Join(home, "jdk"))
	var child *exec.Cmd
	switch engine {
	case "elasticsearch":
		launcher := filepath.Join(home, "lib", "tools", "server-launcher", "*")
		cliOptions := []string{"-Xms4m", "-Xmx64m", "-XX:+UseSerialGC"}
		javaArgs := append(cliOptions, "-cp", launcher, "org.elasticsearch.server.launcher.ServerLauncher")
		child = exec.Command(java, append(javaArgs, args...)...)
		child.Dir = home
		child.Env = append(env,
			"ES_HOME="+home, "ES_PATH_CONF="+config, "ES_TMPDIR="+temp,
			"JAVA="+java, "JAVA_TYPE=bundled JDK", "ES_DISTRIBUTION_TYPE=zip",
			"CLI_JAVA_OPTS="+strings.Join(cliOptions, " "))
		child.Stdin = os.Stdin
	case "opensearch":
		classpath := filepath.Join(home, "lib", "*")
		var javaArgs []string
		if !info {
			parser := exec.Command(java, "-Dquasidock.jvm.options.lines=true", "-cp", classpath,
				"org.opensearch.tools.launchers.JvmOptionsParser", config)
			parser.Dir = data
			parser.Env = append(env, "OPENSEARCH_HOME="+home, "OPENSEARCH_PATH_CONF="+config, "OPENSEARCH_TMPDIR="+temp)
			parser.Stderr = os.Stderr
			options, err := parser.Output()
			if err != nil {
				return fmt.Errorf("parse OpenSearch JVM options: %w", err)
			}
			for _, option := range strings.Split(strings.TrimRight(string(options), "\r\n"), "\n") {
				javaArgs = append(javaArgs, strings.TrimSuffix(option, "\r"))
			}
		}
		javaArgs = append(javaArgs, "-Dopensearch", "-Dopensearch.path.home="+home,
			"-Dopensearch.path.conf="+config, "-Dopensearch.distribution.type=zip", "-Dopensearch.bundled_jdk=true",
			"-cp", classpath, "org.opensearch.bootstrap.OpenSearch")
		child = exec.Command(java, append(javaArgs, args...)...)
		child.Dir = home
		if !info {
			child.Dir = data
		}
		child.Env = env
		child.Stdin = strings.NewReader("\n")
	default:
		return fmt.Errorf("unknown search engine %q", engine)
	}
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	return child.Run()
}

// Publish a complete config directory so concurrent or interrupted starts
// cannot mistake partially copied defaults for an initialized volume.
func seedConfig(source, target string) error {
	if existing, err := os.Stat(target); err == nil && existing.IsDir() {
		return nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(target), ".config-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := os.CopyFS(staging, os.DirFS(source)); err != nil {
		return err
	}
	if err := os.Rename(staging, target); err != nil {
		if existing, statErr := os.Stat(target); statErr == nil && existing.IsDir() {
			return nil
		}
		return err
	}
	return nil
}
