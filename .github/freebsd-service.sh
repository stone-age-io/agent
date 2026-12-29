#!/bin/sh
# Runs as root in a throwaway FreeBSD VM (.github/workflows/freebsd.yml). The real agent
# installs the service; then a stand-in takes its place, which writes down the environment
# it was started with and stays up. The agent itself would need a NATS server for that.
set -eu

bin=/usr/local/bin/agent
out=/tmp/agent.started

fail() { echo "FAIL: $*"; cat /usr/local/etc/rc.d/agent || true; ps -axww | grep -i agent || true; exit 1; }
ok() { echo "ok: $*"; }
started() {
	i=0
	while [ $i -lt 20 ]; do
		[ -s $out ] && return 0
		i=$((i + 1)); sleep 0.5
	done
	return 1
}
stopped() {
	i=0
	while [ $i -lt 20 ]; do
		pgrep -f 'agent-stand-in' >/dev/null || return 0
		i=$((i + 1)); sleep 0.5
	done
	return 1
}

freebsd-version
install -m 0755 ./agent-freebsd $bin
$bin -version
$bin -service install
[ -x /usr/local/etc/rc.d/agent ] || fail "no rc.d script"

cat > $bin.new <<EOF
#!/bin/sh
{ echo "IS_DAEMON=\$IS_DAEMON"; echo "PASSWORD=\${AGENT_PLATFORM_PASSWORD:-}"; echo "ARGS=\$*"; } > $out.tmp
mv $out.tmp $out
exec sh -c 'while :; do sleep 1; done' agent-stand-in
EOF
chmod 0755 $bin.new
cp $bin /tmp/agent-real
mv $bin.new $bin

# Nothing in rc.conf: it starts, as an installed agent always has. "faststart" is what
# FreeBSD runs on boot.
service agent faststart
started || fail "did not start with an empty rc.conf"
grep -qx 'IS_DAEMON=1' $out || fail "the library is not told that it runs as a service"
grep -q '^ARGS=-config /' $out || fail "no -config argument: $(cat $out)"
service agent status || fail "status does not see it running"
ok "starts on boot by default"

service agent stop
stopped || fail "still running after stop"
if service agent status; then fail "status says running after stop"; fi
ok "stops"

# The password, as docs/credentials.md says to give it.
install -m 0600 /dev/null /usr/local/etc/agent.env
echo "AGENT_PLATFORM_PASSWORD='p w\$x'" > /usr/local/etc/agent.env
sysrc agent_env_file=/usr/local/etc/agent.env
rm -f $out
/tmp/agent-real -service start
started || fail "did not start with an env file"
grep -qxF 'PASSWORD=p w$x' $out || fail "the password did not arrive: $(cat $out)"
grep -qx 'IS_DAEMON=1' $out || fail "the env file replaced IS_DAEMON"
if ps -axww -o args | grep -F 'p w$x' | grep -v grep; then fail "ps shows the password"; fi
ok "agent_env_file reaches the agent, and ps does not show it"

rm -f $out
service agent restart
started || fail "did not come back after restart"
service agent stop
stopped || fail "still running after the second stop"
ok "restarts"

sysrc agent_enable=NO
rm -f $out
service agent faststart || true
service agent start || true
sleep 3
[ ! -e $out ] || fail "started although agent_enable is NO"
service agent onestart
started || fail "onestart did not start it"
service agent onestop
stopped || fail "still running after onestop"
ok "agent_enable=NO keeps it off"

/tmp/agent-real -service uninstall
[ ! -e /usr/local/etc/rc.d/agent ] || fail "the rc.d script is still there"
ok "uninstalls"
echo "ALL OK"
