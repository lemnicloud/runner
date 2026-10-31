#!/bin/sh
# Checks against two running instances: i1 (index 11) and i2 (index 12). Run as root.
set -u
. "$(dirname "$0")/lib.sh"

I1=i1
I1_IP=$(jail_ip 11)
I1_GW=$(host_ip 11)
I2_IP=$(jail_ip 12)
EXT_GW=$(netstat -rn -f inet | awk '$1 == "default" { print $2; exit }')
EXT_IP=$(ifconfig vtnet0 | awk '$1 == "inet" { print $2; exit }')

result() { printf '%-58s %s\n' "$1" "$2"; }

# probe <jail> <host> <port>: prints "open" or why it failed, from inside the jail as svc.
probe() {
	jexec -l -U svc "$1" node -e "
		const s = require('node:net').connect({ host: '$2', port: $3 });
		s.setTimeout(3000);
		s.on('connect', () => { console.log('open'); process.exit(0); });
		s.on('timeout', () => { console.log('timeout'); process.exit(1); });
		s.on('error', (e) => { console.log(e.code); process.exit(1); });
	" 2>&1
}

echo "== networking"
result "host -> i1:3000 (edge path)" "$(fetch -qo - http://$I1_IP:3000/ 2>&1)"
result "i1 -> DNS lookup registry.npmjs.org" "$(jexec -l -U svc $I1 node -e "require('node:dns').lookup('registry.npmjs.org', { family: 4 }, (e, a) => console.log(e ? e.code : a))" 2>&1)"
result "i1 -> https://registry.npmjs.org (internet via NAT)" "$(jexec -l -U svc $I1 node -e "fetch('https://registry.npmjs.org/').then(r => console.log(r.status)).catch(e => console.log(e.cause?.code ?? e.message))" 2>&1)"
result "i1 -> i2:3000 (jail to jail, expect blocked)" "$(probe $I1 $I2_IP 3000)"
result "i1 -> $I1_GW:22 (own gateway, expect blocked)" "$(probe $I1 $I1_GW 22)"
result "i1 -> $EXT_IP:22 (host external, expect blocked)" "$(probe $I1 $EXT_IP 22)"
result "i1 -> $EXT_GW:53 (private LAN, expect blocked)" "$(probe $I1 $EXT_GW 53)"
spoofed=$(jexec $I1 /bin/sh -c "ifconfig aj11b inet $I2_IP/31 alias 2>&1 && echo added")
result "i1 root adds i2's address (spoof attempt)" "$spoofed"
result "i1 -> internet from spoofed source (expect blocked)" "$(jexec -l -U svc $I1 node -e "
	const s = require('node:net').connect({ host: '1.1.1.1', port: 443, localAddress: '$I2_IP' });
	s.setTimeout(3000);
	s.on('connect', () => { console.log('open'); process.exit(0); });
	s.on('timeout', () => { console.log('timeout'); process.exit(1); });
	s.on('error', (e) => { console.log(e.code); process.exit(1); });
" 2>&1)"
jexec $I1 ifconfig aj11b inet $I2_IP -alias 2>/dev/null

echo "== ordering (rctl must come before start)"
cat /var/log/angel/$I1/order.log

echo "== rctl rules and usage"
rctl | grep -E "jail:i[12]:"
for j in i1 i2; do echo "$j: $(rctl -hu jail:$j | grep -E '^(memoryuse|vmemoryuse|pcpu|maxproc)=' | tr '\n' ' ')"; done
for j in i1 i2; do echo "$j processes:"; ps -J $j -o pid,rss,command | sed 1d; done

echo "== memory: Buffers outside the V8 heap until the jail cap"
jexec -l -U svc $I1 node -e "
	const b = []; let mb = 0;
	setInterval(() => { b.push(Buffer.alloc(16 * 1048576, 1)); mb += 16; console.log(mb + ' MB'); }, 100);
" 2>&1 | tail -2

echo "== memory: V8 heap growing with a heap limit above the jail cap"
jexec -l -U svc $I1 node --max-old-space-size=1024 -e "
	const a = []; setInterval(() => { for (let i = 0; i < 20; i++) a.push(new Array(1e5).fill(Math.random())); }, 50);
" 2>&1 | grep -E 'FATAL|heap|Killed' | head -2

echo "== memory: V8 heap growing with the instance's heap limit (75% of the cap)"
jexec -l -U svc $I1 node --max-old-space-size=192 -e "
	const a = []; setInterval(() => { for (let i = 0; i < 20; i++) a.push(new Array(1e5).fill(Math.random())); }, 50);
" 2>&1 | grep -E 'FATAL|heap|Killed' | head -2

echo "== swap after memory tests"
swapctl -l | tail -1

echo "== service still answering after memory tests"
fetch -qo - http://$I1_IP:3000/healthz 2>&1; echo
