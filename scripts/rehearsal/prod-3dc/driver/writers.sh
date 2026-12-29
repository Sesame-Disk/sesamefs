#!/bin/sh
# usage: writers.sh <shape> <label>
# One shape of concurrent writers, on fresh libraries. Prints one RESULT line.
#   seq         12 uploads from NA, one after another
#   diff3       NA, EU and Asia at once, each into its own library, 12 rounds
#   same3       NA, EU and Asia at once, all into ONE library, 12 rounds
#   same1       3 at once from NA into ONE library, 12 rounds
#   office-same 6 people, 3 in EU and 3 in Asia, one library, 10-30 s between uploads, 6 each
#   office-diff the same 6 people, one library each
#   office-home office-same with all six sent to the EU backend
#   office12    12 people, 4 per region, one library
#   mixed-same  NA and EU upload while Asia creates folders, one library, 12 rounds
#   mkdir-diff / mkdir-same   like diff3 / same3 with folder creation: HEAD CAS, no upload lease
SHAPE=$1; LABEL=$2
# Every wait names its PIDs: a bare wait would also wait for the clock sampler, forever.
T=$(cat /tmp/token); A="Authorization: Token $T"; W=/tmp/w-$SHAPE; rm -rf "$W"; mkdir -p "$W"
u(){ echo "http://$1.files.rehearsal.test"; }
# Monotonic: the VM clock of a Docker host can step, and a step would fake a latency.
ms(){ awk '{printf "%d\n", $1*1000}' /proc/uptime; }
mklib(){ curl -s -m 60 -X POST -H "$A" -H 'Content-Type: application/json' -d "{\"repo_name\":\"w-$SHAPE-$LABEL-$1-$(date +%s)\"}" "$(u na)/api/v2.1/repos/" | jq -r '.repo_id // .id // empty'; }
up(){ # region lib name
  head -c 64000 /dev/urandom > "$W/f-$3"; s=$(ms)
  l=$(curl -s -m 60 -H "$A" "$(u $1)/api2/repos/$2/upload-link/?p=/" | tr -d '"')
  c=$(curl -s -m 150 -o /dev/null -w '%{http_code}' -F parent_dir=/ -F "file=@$W/f-$3;filename=$3" "$l?ret-json=1")
  echo "$c $(( $(ms)-s )) $2 $3" >> "$W/res"; rm -f "$W/f-$3"
}
mk(){ # region lib name
  s=$(ms); c=$(curl -s -m 150 -o /dev/null -w '%{http_code}' -X POST -H "$A" -d operation=mkdir "$(u $1)/api2/repos/$2/dir/?p=/$3")
  case $c in 201) c=200;; esac
  echo "$c $(( $(ms)-s )) $2 $3" >> "$W/res"
}
office(){ # region... : each person gets the next library, or the only one
  P=""; k=0; for r in $1; do k=$((k+1)); person $r $(echo $libs | awk -v k=$k '{print (NF>1 ? $k : $1)}') p$k $k & P="$P $!"; done; wait $P
}
rounds(){ # op libNA libEU libASIA
  i=0; while [ $i -lt 12 ]; do i=$((i+1)); $1 na $2 n$i & P=$!; $1 eu $3 e$i & P="$P $!"; $1 asia $4 a$i & wait $P $!; done
}
person(){ # region lib name seed
  j=0; while [ $j -lt 6 ]; do j=$((j+1)); sleep $(awk -v s="$4$j" 'BEGIN{srand(s); printf "%.1f", 10+rand()*20}'); up $1 $2 $3-$j; done
}
libs=""; case $SHAPE in diff3|mkdir-diff) n=3;; office-diff) n=6;; *) n=1;; esac
i=0; while [ $i -lt $n ]; do i=$((i+1)); L=$(mklib $i); [ -n "$L" ] || { echo "RESULT $SHAPE FAIL library creation failed"; exit 1; }; libs="$libs $L"; done
sleep 8
set -- $libs
# Largest movement of the wall clock against the monotonic one while the shape runs.
( while :; do awk -v d="$(date +%s%3N)" '{printf "%.0f\n", d-$1*1000}' /proc/uptime >> "$W/clock"; sleep 1; done ) & SAMPLER=$!
t0=$(ms)
case $SHAPE in
  seq) i=0; while [ $i -lt 12 ]; do i=$((i+1)); up na $1 s$i; done;;
  diff3) rounds up $1 $2 $3;;
  same3) rounds up $1 $1 $1;;
  mkdir-diff) rounds mk $1 $2 $3;;
  mkdir-same) rounds mk $1 $1 $1;;
  same1) i=0; while [ $i -lt 12 ]; do i=$((i+1)); P=""; for k in a b c; do up na $1 $k$i & P="$P $!"; done; wait $P; done;;
  office-same|office-diff) office "eu eu eu asia asia asia";;
  office-home) office "eu eu eu eu eu eu";;
  office12) office "eu eu eu eu asia asia asia asia na na na na";;
  mixed-same) i=0; while [ $i -lt 12 ]; do i=$((i+1)); up na $1 n$i & P=$!; up eu $1 e$i & P="$P $!"; mk asia $1 a$i & wait $P $!; done;;
  *) kill $SAMPLER; echo "RESULT $SHAPE FAIL unknown shape"; exit 2;;
esac
el=$(( ($(ms)-t0)/1000 )); kill $SAMPLER 2>/dev/null
# What the clients were told against what NA lists. A failed listing must not read as empty.
sleep 5; : > "$W/listed"; bad=0
for l in $libs; do
  # Not a pipe: jq accepts the empty output of a failed curl and the failure would be lost.
  curl -sf -m 60 -o "$W/listing" -H "$A" "$(u na)/api2/repos/$l/dir/?p=/" \
    && jq -er --arg l "$l" 'if type=="array" then "\($l) /", (.[] | "\($l) \(.name)") else error("not a listing") end' "$W/listing" >> "$W/listed" || bad=1
  rm -f "$W/listing"
done
sort -o "$W/listed" "$W/listed"
awk '$1==200{print $3,$4}' "$W/res" | sort > "$W/ack"; awk '$1!=200{print $3,$4}' "$W/res" | sort > "$W/nack"
lost=$(comm -23 "$W/ack" "$W/listed" | wc -l); pde=$(comm -12 "$W/nack" "$W/listed" | wc -l)
# A name nobody sent is a second copy: the server published one upload twice and renamed it.
awk '{print $3,$4}' "$W/res" | sort > "$W/sent"; dup=$(comm -13 "$W/sent" "$W/listed" | grep -vc ' /$')
[ $bad = 0 ] || { lost=UNKNOWN; pde=UNKNOWN; dup=UNKNOWN; }
case $SHAPE in seq) want=12;; office12) want=72;; *) want=36;; esac
got=$(wc -l < "$W/res"); [ "$got" = $want ] || got="$got(INCOMPLETE,expected_$want)"
echo "RESULT $SHAPE $LABEL ok=$(wc -l < "$W/ack")/$got $(awk '$1!=200{print $1}' "$W/res" | sort | uniq -c | awk '{printf "http%s=%s ",$2,$1}')$(awk '$1==200{print $2}' "$W/res" | sort -n | awk '{a[NR]=$1} END{if(NR)printf "p50=%dms p95=%dms max=%dms",a[int(NR*.5)+1>NR?NR:int(NR*.5)+1],a[int(NR*.95)+1>NR?NR:int(NR*.95)+1],a[NR]}') elapsed=${el}s lost=$lost published_despite_error=$pde duplicated=$dup clock_moved=$(sort -n "$W/clock" | awk 'NR==1{m=$1}{x=$1}END{print x-m}')ms"
# 000: the request got no HTTP answer. That, or nothing acknowledged, measures the harness, not SesameFS.
if grep -q '^000 ' "$W/res" || [ ! -s "$W/ack" ]; then echo "INVALID $SHAPE $LABEL: requests without an answer, or none acknowledged"; exit 1; fi
[ "$lost" = 0 ] && [ "$pde" = 0 ] && [ "$dup" = 0 ] && [ "$got" = $want ]
