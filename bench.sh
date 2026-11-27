#!/bin/bash
# usage: bench.sh <tls:0|1> <mode> <n> <c>
cd /work/carol/payrelay
RP=$(pgrep -x relay)
URL=ws://localhost:7447/; [ "$1" = 1 ] && URL=wss://localhost:7447/
cpu() { awk '{print $14+$15}' /proc/$RP/stat; }
c0=$(cpu)
out=$(taskset -c 4-19 ./bin/flood -url $URL -mode $2 -n $3 -c $4 -probe $(cat probe.sk) -authurl ws://localhost:7447/ $FLOODARGS 2>&1 | tail -3)
c1=$(cpu)
echo "tls=$1 $out" | tr '\n' ' '; echo
n=$(echo "$out" | grep -o 'opened=[0-9]*' | cut -d= -f2)
awk -v a=$c0 -v b=$c1 -v n=$n 'BEGIN{printf "relay cpu=%.1fs  per conn=%.0f us\n",(b-a)/100,(b-a)/100/n*1e6}'
grep VmHWM /proc/$RP/status
