#!/bin/bash
# Throwaway: what keeps the kind worker from exiting.
C=k4all-operator-test-e2e; W=$C-worker
uname -r
state() {
  echo "--- nfs mounts, per mount namespace"
  sudo bash -c 'for p in /proc/[0-9]*; do n=$(readlink $p/ns/mnt 2>/dev/null) || continue; [ -n "${s[$((${n//[^0-9]/}))]}" ] && continue; s[$((${n//[^0-9]/}))]=1; m=$(grep -E " nfs4? | nfsd " $p/mountinfo 2>/dev/null) && echo "$p $(tr "\\0" " " <$p/cmdline | cut -c1-80): $m"; done'
  echo "--- nfsd threads, clients"
  ps -eo pid,ppid,stat,wchan:32,comm | grep -E 'nfs|rpc|lockd|mountd' | grep -v grep
  sudo cat /proc/fs/nfsfs/servers /proc/fs/nfsfs/volumes 2>/dev/null
  echo "--- D and Z tasks"
  ps -eo pid,ppid,stat,wchan:32,args | awk '$3 ~ /^[DZ]/' | cut -c1-200
}
stacks() {
  for p in $(ps -eo pid,stat | awk '$2 ~ /^D/{print $1}'); do
    echo "stack of $p $(cat /proc/$p/comm)"; sudo cat /proc/$p/stack; done
  init=$1; echo "stacks of init $init"; sudo cat /proc/$init/stack /proc/$init/status 2>/dev/null | head -40
  for p in $(pgrep -x 'nfsd|kworker.*nfs.*'); do echo "nfsd $p"; sudo cat /proc/$p/stack; break; done
}
init=$(docker inspect -f '{{.State.Pid}}' $W)
echo "=== before"; state
start=$(date +%s)
kind delete cluster --name $C; rc=$?
echo "=== RESULT rc=$rc after $(($(date +%s)-start))s"
[ $rc = 0 ] && exit 0
state; stacks "$init"
echo w | sudo tee /proc/sysrq-trigger >/dev/null; sudo dmesg | tail -150
for i in $(seq 1 40); do
  sleep 10
  if docker rm -f -v $W; then echo "=== GONE after $(($(date +%s)-start))s"; sudo dmesg | tail -20; exit 0; fi
done
state; stacks "$init"
echo "=== NEVER GONE"
