#!/bin/bash
# Starts zf-gnmi under EOS's ProcMgr, from the EOS CLI:
#
#   daemon zf-gnmi
#      exec /mnt/flash/zf-gnmi/run.sh
#      no shutdown
#
# ProcMgr doesn't set a working directory, and zf-gnmi keeps zf-gnmi-data/ in
# its own, so this changes to the folder it is installed in first. If
# management is in a VRF, replace the last line with:
#   exec ip netns exec ns-<VRF> ./zf-gnmi "$@"
cd "$(dirname "$0")" || exit 1
exec ./zf-gnmi "$@"
