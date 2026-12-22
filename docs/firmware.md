# Updating firmware

`zfctl firmware` updates module firmware through the server, so collection on the other modules carries on.

```bash
zfctl firmware update swp6 IMAGE.bin                    # download into the inactive bank only (link stays up)
zfctl firmware update swp1-8 IMAGE.bin --commit         # download, run and commit (asks first; --yes to skip)
zfctl firmware                                          # banks, running and committed image per module
zfctl firmware run swp6                                 # run the image in the inactive bank
zfctl firmware commit swp6                              # make the running image the boot image
zfctl firmware abort swp6                               # cancel the job (a download in progress is aborted)
zfctl firmware images                                   # images cached on the switch
zfctl firmware images rm 8b7a2a41                       # delete one no job is using
```

## How an update works

- **The steps follow CMIS:** *download* writes the inactive bank and doesn't disturb the link; *run* resets the
  module onto that bank (the link goes down briefly); *commit* makes the running image the one it boots. `--run`
  downloads and runs; `--commit` downloads, runs and commits.
- **Modes:** download works in any mode that accepts operator actions. Run and commit are disruptive and need
  `debug`, so `zfctl` sets `debug` on the interfaces for the job and puts each back in its own mode afterwards,
  also after a failure or Ctrl-C. With `-n` it starts the job and exits without restoring modes. If the session drops
  mid-job, the job still finishes on the switch but the modes aren't restored: set them back with
  `zfctl state set-mode`.
- **The image:** `zfctl` checks it locally, then uploads it once (via gNOI `File.Put`) unless the switch already has
  it. The server checks it again and keeps it by SHA-256 in `zf-gnmi-data/firmware/`. Plain images and `PACK`
  bundles are accepted; from a bundle, each module gets the entry matching its product ID.
- **What a module gets:** a module already running and committed at the image's version is skipped (`--force`
  downloads anyway). The image's product ID must match the module's. A download or run is refused while the running
  image isn't committed, and `zfctl firmware` marks such a module `uncommitted: commit before the next update or
  run`.
- **Remote ends:** `--remote` updates the link's remote-end module(s) instead (`--far-module N` for one), for remote
  ends no zf-gnmi manages, such as a NIC. A remote end that is another module on the same switch is refused: update it
  from its own interface.
- **Checking afterwards:** zf-gnmi re-reads a remote end's firmware whenever it sees that end come back: the link is
  up again, the module restarted, or a different module (another serial) is now there. If the remote device
  resets its module onto another image, the new version shows up within one telemetry poll (15 s).
  `zfctl firmware read <interfaces>` re-reads it right away.
- **Results:** one line per module in the job output (`downloaded 0.5.19 (was running 0.5.17) in 9m51s; running
  0.5.19; committed`), progress every 10%, and `zfctl jobs --id N --interfaces` afterwards.
- **Duration per module:** Cumulus about 13 s. SONiC about 6.5 min alone, about 17.5 min each with four at once
  (they share the I2C bus). EOS about 45 min while the switch collects, about 10 min with the other interfaces in
  `down`, since every EOS register read shares one bus arbiter.

At most `firmware-concurrency` modules (default 4) update at once, and uploaded images are kept up to
`firmware-cache-size`; see [Configuration](configuration.md).

## Platform notes

- **Cumulus on Spectrum:** some modules stay in low power after a run, and the switch only powers such a module up
  again through a module reset, which boots the committed image. So with `--commit` the job confirms the new image is
  running, commits it, resets the module, and checks it came up on the new image, rolling back to the previous one if
  not. Without `--commit` the run can't complete there: the module is reset back and the job fails. Because the image
  is committed before it's seen in high power, use images already proven elsewhere.
  `cumulus-firmware-commit-before-reset: false` turns this off. Modules that come back by themselves are
  unaffected.
- **SONiC:** the job makes two CONFIG_DB changes, running config only. Each is recorded in `state.db` first, put back
  only if still as the job set it (an operator's change wins), and restored at startup if the server stopped mid-job.
  - During the download the module's ports get `dom_polling: disabled`, so xcvrd's once-a-minute firmware read
    doesn't land in the middle of a block, which fails the download with "CMDID changed under us". xcvrd's DOM values
    for the module go stale meanwhile. `sonic-firmware-pause-dom: false` turns it off.
  - After a run, the ports are set admin down and back up so xcvrd brings the module back; ports the operator had
    down are left alone. With `sonic-firmware-port-toggle: false` the job ends after the run and the ports must be
    toggled by hand.

## Over gNMI

Other clients can drive the same update: upload the image with gNOI `File.Put`, then `Set …/firmware/update`. See
[gNMI reference: Actions](gnmi.md#actions-set).
