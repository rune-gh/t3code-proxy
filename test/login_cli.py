"""Check OAuth command exit codes and Claude login diagnostics with synthetic inputs."""

import http.client
import socket
import subprocess
import sys
import tempfile
import threading
from pathlib import Path
from urllib.parse import parse_qs, urlencode, urlsplit


def callback_listener():
    # Match Go's ":port" listener. On macOS, binding only 127.0.0.1 can
    # leave the same port available to a dual-stack wildcard listener.
    if socket.has_dualstack_ipv6():
        return socket.create_server(("::", 0), family=socket.AF_INET6, dualstack_ipv6=True)
    return socket.create_server(("0.0.0.0", 0))


def check_claude_callback(binary, mismatch):
    with tempfile.TemporaryDirectory() as directory:
        with callback_listener() as listener:
            port = listener.getsockname()[1]
        config = Path(directory, "config.yaml")
        browser = Path(directory, "open" if sys.platform == "darwin" else "xdg-open")
        auth_url = Path(directory, "auth-url")
        # Succeed on the availability check, then force the CLI's browser fallback.
        browser.write_text(
            '#!/bin/sh\n[ "$1" = about:blank ] && exit 0\n'
            '[ -s "$TEST_AUTH_URL" ] && exit 0\n'
            'printf "%s" "$1" > "$TEST_AUTH_URL"\nexit 1\n',
            encoding="utf-8",
        )
        browser.chmod(0o700)
        # Keep both credentials and the token exchange off production services.
        config.write_text(
            "config-version: 8\noauth:\n  auth-dir: ./auths\n"
            "observability:\n  logs:\n    debug: true\n"
            "requests:\n  proxy-url: http://127.0.0.1:1\n",
            encoding="utf-8",
        )
        command = [binary, "-local-model", "-config", config, "-claude-login",
                   "-oauth-callback-port", str(port)]
        with subprocess.Popen(
            command, cwd=directory, env={"HOME": directory, "PATH": directory, "TEST_AUTH_URL": str(auth_url)},
            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            text=True,
        ) as process:
            timer = threading.Timer(15, process.kill)
            timer.start()
            try:
                startup_log = []
                for line in process.stdout:
                    startup_log.append(line)
                    if "Waiting for Claude authentication callback" in line:
                        break
                else:
                    raise AssertionError("Claude login did not reach the callback")
                expected = parse_qs(urlsplit(auth_url.read_text()).query)["state"][0]

                received = "test-wrong-state" if mismatch else expected
                code = "test-callback-code"
                query = urlencode({"code": code, "state": received})
                client = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
                try:
                    client.request("GET", "/callback?" + query)
                    assert client.getresponse().status == 302
                finally:
                    client.close()
                log = "".join(startup_log) + process.stdout.read()
                assert process.wait() == 1, "failed callback must return exit status 1"
                diagnostic = "state mismatch" if mismatch else "exchanging for tokens"
                assert diagnostic in log.lower(), "missing callback diagnostic"
                assert all(value not in log for value in (code, received, expected)), \
                    "callback credentials appeared in logs"
            finally:
                timer.cancel()
                if process.poll() is None:
                    process.kill()


def check_failure_status(binary):
    with tempfile.TemporaryDirectory() as directory:
        config = Path(directory, "config.yaml")
        config.write_text("config-version: 8\noauth:\n  auth-dir: ./auths\n", encoding="utf-8")

        def run(*args):
            return subprocess.run(
                [binary, "-config", config, "-local-model", "-no-browser", *args],
                cwd=directory, env={"HOME": directory}, stdin=subprocess.DEVNULL,
                capture_output=True, timeout=10,
            )

        for flag in ("claude", "codex", "codex-device", "antigravity", "xai", "kimi", "kimi-ai", "devin", "meta"):
            result = run(f"-{flag}-login", "-login-proxy", "invalid-proxy")
            assert result.returncode == 1 and b"invalid login proxy" in result.stdout + result.stderr, flag
        with callback_listener() as occupied:
            for flag in ("claude", "codex"):
                result = run(f"-{flag}-login", "-oauth-callback-port", str(occupied.getsockname()[1]))
                assert result.returncode == 13, flag


if __name__ == "__main__":
    binary = Path(sys.argv[1]).resolve()
    check_failure_status(binary)
    for mismatch in (True, False):
        check_claude_callback(binary, mismatch)
