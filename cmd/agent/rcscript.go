package main

// rcScript replaces the service library's own rc.d script on FreeBSD. That one never
// calls load_rc_config, so nothing in rc.conf reached the agent: not agent_enable, and
// not a password. The {{placeholders}} are the library's, filled in by `-service install`.
//
// agent_enable defaults to YES, unlike most rc.d scripts, because installing the service
// has always been enough to start it on boot. IS_DAEMON tells the library that it runs as
// a service. It is exported, not put in agent_env, which belongs to rc.conf.
const rcScript = `#!/bin/sh

# PROVIDE: agent
# REQUIRE: SERVERS
# KEYWORD: shutdown
#
# Settings for /etc/rc.conf:
#   agent_enable    "NO" keeps the agent from starting. Default "YES".
#   agent_env_file  A file of NAME='value' lines for the agent's environment.

. /etc/rc.subr

name="agent"
rcvar="agent_enable"

load_rc_config "$name"
: ${agent_enable:="YES"}

export IS_DAEMON=1

pidfile="/var/run/${name}.pid"
command="/usr/sbin/daemon"
command_args="-P ${pidfile} -r -t \"${name}: daemon\" {{Path}}{{range Arguments}} {{.}}{{end}}"

run_rc_command "$1"
`
