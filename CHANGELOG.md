# Changelog

## [1.32.2](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.32.1...v1.32.2) (2027-01-02)


### Bug Fixes

* **applephotos:** resolve only live nodes and reuse file hashes between passes ([32a3de0](https://github.com/s3ntin3l8/branchdam-agent/commit/32a3de054b653d299863cf765a3f6452bc5de7e0))
* **mcp:** redact single-quoted PostgreSQL DSN passwords and harden loopback statusapi ([96030ca](https://github.com/s3ntin3l8/branchdam-agent/commit/96030ca26bba55e3a48c62d6cbd010c6a42a8040))
* **mcp:** redact spaced and backslash-escaped DSN password values ([82bbc8f](https://github.com/s3ntin3l8/branchdam-agent/commit/82bbc8f8abe8475817741b4f2c07c8f95d0f11aa))

## [1.32.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.32.0...v1.32.1) (2026-12-27)


### Bug Fixes

* **resolve:** do not download online-only cloud files to identify clips ([9c06c9b](https://github.com/s3ntin3l8/branchdam-agent/commit/9c06c9b0315685aede47d51b2427f86d1e5cc4e8))
* **tray:** the server shows as unreachable after a self-update until the next check ([c251f12](https://github.com/s3ntin3l8/branchdam-agent/commit/c251f1256df5d35028d48cac7d67f7e87ffd86c2)), refs [#740](https://github.com/s3ntin3l8/branchdam-agent/issues/740)

## [1.32.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.31.0...v1.32.0) (2026-12-27)


### Features

* **resolve:** find the project server and try its default login ([f534134](https://github.com/s3ntin3l8/branchdam-agent/commit/f534134023aa6880e7cafdf8ead43b41a2bd9f1f))
* **resolve:** remove the DaVinci Resolve render hook ([#718](https://github.com/s3ntin3l8/branchdam-agent/issues/718)) ([29875e8](https://github.com/s3ntin3l8/branchdam-agent/commit/29875e8cb15bb7d6b76847a403e239b4b8c3ae6f))
* **resolve:** send fast hashes for clips it cannot identify ([9940653](https://github.com/s3ntin3l8/branchdam-agent/commit/99406531edb56d816bee53f27788a057d2fdbe04))
* **resolve:** send finished render jobs with the timeline snapshot ([c2735c9](https://github.com/s3ntin3l8/branchdam-agent/commit/c2735c9d1c16eb6889379b86662e0efae52bfb82))
* **resolve:** sync every local project database alongside the PostgreSQL server ([3336939](https://github.com/s3ntin3l8/branchdam-agent/commit/33369396a2c1de61ce4b56c46dd0663335498eb8))
* **tray:** gate import progress reports on a server capability ([6f8bc89](https://github.com/s3ntin3l8/branchdam-agent/commit/6f8bc89ed772affcaae83ac5bfed79e9d8d9bf3f))
* **tray:** show the server's permanently failed event count from the handshake ([6d780c4](https://github.com/s3ntin3l8/branchdam-agent/commit/6d780c49a6d613c42e6a072ace7d4e9346ff4a54))
* **ui:** enter the Resolve project server and local projects in settings ([715309e](https://github.com/s3ntin3l8/branchdam-agent/commit/715309e7610a6fe54d0b393c4e3421b913b58871))


### Bug Fixes

* **ingest:** a hung exiftool stalls the whole import ([6d8d4b0](https://github.com/s3ntin3l8/branchdam-agent/commit/6d8d4b07935c4adcf24e379871faaee2840cab6f))
* **resolve:** a project with only titles fails every sync pass ([e97f257](https://github.com/s3ntin3l8/branchdam-agent/commit/e97f257529f0071ebad356a66655d78f30039287))

## [1.31.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.30.0...v1.31.0) (2026-12-26)


### Features

* **ingest:** send ratings and flags from local sidecars ([da159d0](https://github.com/s3ntin3l8/branchdam-agent/commit/da159d00d10c0ff59ca1c5c5f2408433216a1b7d))
* **ingest:** support the device setting hide and review ([f0c95c5](https://github.com/s3ntin3l8/branchdam-agent/commit/f0c95c5ba66201f98cbcb296b43ea36d3ea83fea))
* **ingest:** upload an edit inbox folder ([3019fe2](https://github.com/s3ntin3l8/branchdam-agent/commit/3019fe2eef18192a4ea64379f4331d51c9a37cb0))
* **luminar:** send colour labels, and correct the journal mode in the docs ([00d3478](https://github.com/s3ntin3l8/branchdam-agent/commit/00d347828e02c3b9c0f207d647e179b1559acaae))
* **tray:** act on handshake capabilities and minClientVersion, and classify tus error codes ([54cc4bf](https://github.com/s3ntin3l8/branchdam-agent/commit/54cc4bf1a098e23cad2a142cc88a80bb54aeb9f4))
* **tray:** handle the ACCOUNT_DISABLED agent error code ([683c9ed](https://github.com/s3ntin3l8/branchdam-agent/commit/683c9ed47e27623e96f28c57081749a53695ad0a))
* **ui:** free up space by releasing local copies ([bb6255b](https://github.com/s3ntin3l8/branchdam-agent/commit/bb6255b70e10f35e37e12a781d24d393e8fc8207))


### Bug Fixes

* **autostart:** do not start or stop a tray when toggling start-on-login on macOS ([948b6c5](https://github.com/s3ntin3l8/branchdam-agent/commit/948b6c574e0af72b3b4f6f0b5273193367560707))
* **branchdam:** bound the JSON and attestation response reads ([b1c2056](https://github.com/s3ntin3l8/branchdam-agent/commit/b1c20565ee9d3c32fb986ed56d6f8b306c701b87))
* **branchdam:** classify the PATH_RESERVED and PATH_CONFLICT rebase codes as fatal ([7591d67](https://github.com/s3ntin3l8/branchdam-agent/commit/7591d670bd198091d6456611e561447995d93745))
* **branchdam:** require the node uuid and hash in a single-request upload answer ([8b62f61](https://github.com/s3ntin3l8/branchdam-agent/commit/8b62f61b0124596a14cb1493d388bdb1e1341b87))
* **branchdam:** use the server's real error codes in the retry classification ([2812c49](https://github.com/s3ntin3l8/branchdam-agent/commit/2812c49c5aafefc393473b826982b72ac7a815d5))
* **config:** keep ${VAR} placeholders when a list setting is saved ([ee46458](https://github.com/s3ntin3l8/branchdam-agent/commit/ee46458a2461ddb6730b0e3afb1f9973372d453f))
* **config:** warn about unknown keys in config.yaml ([f7c43b7](https://github.com/s3ntin3l8/branchdam-agent/commit/f7c43b767c3d0a31ee75b2245b5d1ab26dbef572))
* **ingest:** a large archive copy must not outlive the drain pass deadline and wedge the queue ([e386fcc](https://github.com/s3ntin3l8/branchdam-agent/commit/e386fcc493cfabd419fa72fb98096d0a0a618424))
* **ingest:** a local read error in a queued upload must not count as an unreachable server ([41f4655](https://github.com/s3ntin3l8/branchdam-agent/commit/41f4655c6877ce6012637560a75fef364b75194e))
* **ingest:** do not cut a large card off after 10 minutes on the command line ([79f544c](https://github.com/s3ntin3l8/branchdam-agent/commit/79f544c78dff0d2f2dda7f72f4d4f1e095fef1a7))
* **ingest:** do not report a mass deletion when the edit volume is gone but its folder remains ([79adbee](https://github.com/s3ntin3l8/branchdam-agent/commit/79adbee155856ee232d4e2ad5027ab55bd59035a))
* **ingest:** do not treat another copy's Tier-0 staging node as proof that a file is archived ([5075260](https://github.com/s3ntin3l8/branchdam-agent/commit/50752607879521101dcd31f144803a256d62cf15))
* **ingest:** give an IMG_1.CR3.xmp sidecar its master's collision suffix in NAS and offline modes ([79b68c2](https://github.com/s3ntin3l8/branchdam-agent/commit/79b68c29559cc83377fd6150fed0e23633b39e92)), refs [#594](https://github.com/s3ntin3l8/branchdam-agent/issues/594)
* **ingest:** hold the row while a local copy is moved, so the deletion sweep cannot trash the server's node ([b811f3c](https://github.com/s3ntin3l8/branchdam-agent/commit/b811f3cce20b736014ca3820d750db7dce1cc4d4))
* **ingest:** keep a local copy the server asked to remove until its archive copy is done ([edef2ba](https://github.com/s3ntin3l8/branchdam-agent/commit/edef2ba0e5d6b07153d650636018c13ebe50a1d4))
* **ingest:** name server.baseUrl when an upload is held because the server redirects ([18cf66e](https://github.com/s3ntin3l8/branchdam-agent/commit/18cf66e50be5aa91a01a03961ec7ffa9f889cc94))
* **ingest:** read the camera serial from the same tags as the server ([38c7423](https://github.com/s3ntin3l8/branchdam-agent/commit/38c742390e380acc8fafecc25aaf7c77c5cccaf0)), refs [#613](https://github.com/s3ntin3l8/branchdam-agent/issues/613)
* **ingest:** refuse to archive into an unmounted archive root ([696c62f](https://github.com/s3ntin3l8/branchdam-agent/commit/696c62feb8a11931a6fefe61dff0495578253acf))
* **ingest:** repair a FAILED archive copy on offline re-ingest ([1c95a09](https://github.com/s3ntin3l8/branchdam-agent/commit/1c95a095a5ba315053f070bcf6cda2a0230343bf))
* **ingest:** strip the Pixel .RAW-NN marker in the naming.Stem port ([b5ff4de](https://github.com/s3ntin3l8/branchdam-agent/commit/b5ff4deb6725a08d7884a02860e2d7c8a604a8d7))
* **ingest:** write NAS-mode copies to a temp name so a killed ingest leaves no truncated master ([8b805f2](https://github.com/s3ntin3l8/branchdam-agent/commit/8b805f238b5d858cdacc33072adacffc49a2b3d1))
* **luminar:** do not pair a derivative with a same-named source in another folder ([b3d2736](https://github.com/s3ntin3l8/branchdam-agent/commit/b3d27360067da69d582f4ca4bf17ddd0a28b7fc0))
* **luminar:** do not report untouched or only rotated photos as edited ([e818c13](https://github.com/s3ntin3l8/branchdam-agent/commit/e818c136486acf2653337565a05b645a7ef3c173))
* **luminar:** escape the catalog path when building the SQLite URI ([2d58439](https://github.com/s3ntin3l8/branchdam-agent/commit/2d58439478538e880e2215897f1919bfa1e5b0ff))
* **luminar:** wait briefly when the catalog is locked ([73fa165](https://github.com/s3ntin3l8/branchdam-agent/commit/73fa1654b06333ac4fccf7f853b8bd4b631888e0)), refs [#617](https://github.com/s3ntin3l8/branchdam-agent/issues/617)
* **nodeindex:** carry content-hash progress across passes so later and large files resolve ([3f4d7f3](https://github.com/s3ntin3l8/branchdam-agent/commit/3f4d7f370e04e15504fc83462e4f06f7090c8501))
* **nodeindex:** do not let one slow in-budget file block every later path ([9b235ec](https://github.com/s3ntin3l8/branchdam-agent/commit/9b235ec7bbfbd2f8a5f1961ebc135a3393d1f753))
* **nodeindex:** treat an unreadable file as unresolved instead of aborting the sync ([3fb0693](https://github.com/s3ntin3l8/branchdam-agent/commit/3fb0693395a8838d8e942504f49eec2856f7f60e))
* **queue:** opening a new queue.db from two processes at once must not fail ([919b375](https://github.com/s3ntin3l8/branchdam-agent/commit/919b3750f5fa618cf5e965025f79f721d7d3998e)), refs [#615](https://github.com/s3ntin3l8/branchdam-agent/issues/615)
* **resolve:** do not lose the whole pass when hashing outlasts the 30 s timeout ([02dafd0](https://github.com/s3ntin3l8/branchdam-agent/commit/02dafd07fd786b913aa6428f196504bd3d6614d8))
* **resolve:** keep the render hook running after one failed manifest ([8fcf5a1](https://github.com/s3ntin3l8/branchdam-agent/commit/8fcf5a1e42c9b704a748135f6c12aa85c68b2cec))
* **resolve:** skip a timeline item without a media path instead of failing the sync ([9ff224a](https://github.com/s3ntin3l8/branchdam-agent/commit/9ff224a0371a3697ddda7dc98ce52ca6d19db6af)), refs [#619](https://github.com/s3ntin3l8/branchdam-agent/issues/619)
* **tray:** bind the single-instance port before touching the session token or the queue ([15fbb7d](https://github.com/s3ntin3l8/branchdam-agent/commit/15fbb7d0596747c7776e14cff5e828fb298f3316))
* **tray:** do not auto-import every card from a drive letter after "Always auto-import" on Windows ([17264ae](https://github.com/s3ntin3l8/branchdam-agent/commit/17264ae4de5a15d258ff450f4a7e9e72e2c954a4))
* **tray:** do not let a detector restart cancel a detected import that is already copying ([e7299c5](https://github.com/s3ntin3l8/branchdam-agent/commit/e7299c5fb9479969a0bd7d3492a6eb2fe2aab949))
* **tray:** enable "Ingest now" on Windows when no card folders are configured ([030819b](https://github.com/s3ntin3l8/branchdam-agent/commit/030819bebd9155ad34b04ec4bfa0d914d1a14931))
* **tray:** honour pause for an import that has not started copying ([d0b56fc](https://github.com/s3ntin3l8/branchdam-agent/commit/d0b56fc8c624407c5fefd04f81075de750b0c4e6))
* **tray:** keep offering a card whose import prompt was interrupted by a settings save ([6b52443](https://github.com/s3ntin3l8/branchdam-agent/commit/6b524438166d27e4a0d64f17e4d31d57e4cc8f76))
* **tray:** notice a card swapped while another import is running ([12a5673](https://github.com/s3ntin3l8/branchdam-agent/commit/12a56736d7eb30f892e859bed6f6ff3754fc0821))
* **tray:** pick up the server's naming template after an offline start ([ca97432](https://github.com/s3ntin3l8/branchdam-agent/commit/ca974326da3fe33e054a5cc62e2f089fc918b4ae))
* **tray:** relaunch after an update even when a window request is still open ([0035b03](https://github.com/s3ntin3l8/branchdam-agent/commit/0035b0398e9a725666f46d2c758476c077f3d69f))
* **tray:** send "Also trash on server?" only for the copies the prompt counted ([f3bb5cc](https://github.com/s3ntin3l8/branchdam-agent/commit/f3bb5cc572993a27df917726bb62190f2e922332))
* **tray:** show that Quit is waiting for the running import ([9d01af0](https://github.com/s3ntin3l8/branchdam-agent/commit/9d01af0425ae8ee407083f8e8f68b2bc77ec5fc6)), refs [#607](https://github.com/s3ntin3l8/branchdam-agent/issues/607)
* **tray:** tell the user when an import fails or its prompt expires ([368facb](https://github.com/s3ntin3l8/branchdam-agent/commit/368facb03dde5ac45d19b4db59d510c6cae66347))
* **ui:** bound the tray API response read in the window process ([746cbe7](https://github.com/s3ntin3l8/branchdam-agent/commit/746cbe7c44ad9363a686638e6c7831cda0462813))
* **ui:** do not reload the settings form over a half-typed field ([ef53280](https://github.com/s3ntin3l8/branchdam-agent/commit/ef532809d852d6e4bc8bccdffa131d6f70cdc478))
* **ui:** label the settings fields and announce errors for assistive technology ([7d90de8](https://github.com/s3ntin3l8/branchdam-agent/commit/7d90de8de12598e9487e47edce52e8c995d7428a))

## [1.30.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.29.1...v1.30.0) (2026-12-23)


### Features

* **selfupdate:** accept only updates signed on main or a version tag ([#630](https://github.com/s3ntin3l8/branchdam-agent/issues/630)) ([d2c0b8a](https://github.com/s3ntin3l8/branchdam-agent/commit/d2c0b8a687fc0d6ebc56cc6b55b09bdd381dfe8c))
* **selfupdate:** verify that a signed update states the version being installed ([#628](https://github.com/s3ntin3l8/branchdam-agent/issues/628)) ([be279be](https://github.com/s3ntin3l8/branchdam-agent/commit/be279be4766597357c0dadf97b5642d65863dab7))


### Bug Fixes

* **branchdam:** refuse redirects on JSON and single-request upload calls ([#627](https://github.com/s3ntin3l8/branchdam-agent/issues/627)) ([ce98053](https://github.com/s3ntin3l8/branchdam-agent/commit/ce98053402b63cd406a62970993e60eca47954eb))
* **ingest:** skip editing-app cache files in folder and card imports ([#566](https://github.com/s3ntin3l8/branchdam-agent/issues/566)) ([3732f6c](https://github.com/s3ntin3l8/branchdam-agent/commit/3732f6c5dd63cb4c2982cfec6de3fa593e1fde15))
* **ingest:** wait out a server restart before holding the rest of an upload ([#567](https://github.com/s3ntin3l8/branchdam-agent/issues/567)) ([8663af1](https://github.com/s3ntin3l8/branchdam-agent/commit/8663af1045fb6cdca890c10cf729340fb72673ea))
* **mcp:** accept only detected cards and configured import folders in start_ingest ([#626](https://github.com/s3ntin3l8/branchdam-agent/issues/626)) ([ece1484](https://github.com/s3ntin3l8/branchdam-agent/commit/ece1484ae0b4f05d76b71b2c5e4caf013f7da491))

## [1.29.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.29.0...v1.29.1) (2026-12-21)


### Bug Fixes

* **tray:** report the ratings, picks and rejects a Luminar sync sent, not only "emitted" edges ([3effcad](https://github.com/s3ntin3l8/branchdam-agent/commit/3effcad893ff04f4950846f1cc1b9964942c83f2))
* **tray:** send telemetry without a working copy folder, and make skips and the Windows tray log visible ([85f74fe](https://github.com/s3ntin3l8/branchdam-agent/commit/85f74feb8a5df58080b63df9a102f269398505d2))
* **ui:** explain Windows removable-drive detection and list detected drives ([f4961f7](https://github.com/s3ntin3l8/branchdam-agent/commit/f4961f71e098fc4421be2cf4c38eea579686a318))

## [1.29.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.28.0...v1.29.0) (2026-12-20)


### Features

* **ingest:** keep server-trashed files out of the offline ingest registration ([886200e](https://github.com/s3ntin3l8/branchdam-agent/commit/886200ed53739780b968245f8a552f7e834f1a17))
* **ingest:** re-sort local scratch copies to match the server's current paths ([d34e7c1](https://github.com/s3ntin3l8/branchdam-agent/commit/d34e7c17b881df98e4712054bf503ddbf91f021c))
* **ingest:** upload a folder in place, without a local copy, chosen per import ([4a7d4c5](https://github.com/s3ntin3l8/branchdam-agent/commit/4a7d4c5f0c095fa9bd4693da720df97779c74771))
* **luminar-sync:** send catalog snapshots of ratings, picks, colour labels and edit state ([62871ad](https://github.com/s3ntin3l8/branchdam-agent/commit/62871ad54d6b6aadb568289ca6437e30b2d21802))
* **luminar:** send ratings, picks, rejects and edit steps to branchDAM ([e4efb44](https://github.com/s3ntin3l8/branchdam-agent/commit/e4efb446b33f16d1ddf235d12ea4bd081328994f))
* **tray:** list deleted local edit copies in the status window ([801cb0a](https://github.com/s3ntin3l8/branchdam-agent/commit/801cb0a29d356358a5b13641c5bf878c89509115))
* **tray:** list pending deleted local copies on the tray status page ([4d2b0cd](https://github.com/s3ntin3l8/branchdam-agent/commit/4d2b0cddfdf8f3dc9f77da72fc7ba658372a9fea))
* **ui:** drop the node index path setting; catalog syncs resolve files without it ([3d65bd1](https://github.com/s3ntin3l8/branchdam-agent/commit/3d65bd17d4f193188e2895bf7df42b8686f749b7))


### Bug Fixes

* **prune:** compare against node-status ingestFullHash when present ([69ee30b](https://github.com/s3ntin3l8/branchdam-agent/commit/69ee30ba8e1a3fd3108230c2621c5212e37f2f17))
* **tray:** send the catalog path in Luminar sync edge evidence ([84207cf](https://github.com/s3ntin3l8/branchdam-agent/commit/84207cfea1e8478d4b3b0b301f772069f98e228d))

## [1.28.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.27.0...v1.28.0) (2026-12-19)


### Features

* **ingest:** pause imports when the server is full and show its free space ([44b6e51](https://github.com/s3ntin3l8/branchdam-agent/commit/44b6e5140394b3aabc95e04777c3458b760791a4))
* **ingest:** remove the local edit copy of an asset the server trashed everywhere ([162aa18](https://github.com/s3ntin3l8/branchdam-agent/commit/162aa18ab9e8ab8532df639769c8b221379ca799))
* **ingest:** report deleted local edit copies per the device's delete default ([c8f40ae](https://github.com/s3ntin3l8/branchdam-agent/commit/c8f40ae2aba3f72616e3d27d3498aa4d76603938))
* **ingest:** stop offering files the server reports as trashed ([3d986b1](https://github.com/s3ntin3l8/branchdam-agent/commit/3d986b1e90043866c59e5c9be1cb5d7fdd075fa5))

## [1.27.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.26.0...v1.27.0) (2026-12-16)


### Features

* **selfupdate:** refresh the bundled ExifTool in the macOS app during self-update ([e3c4825](https://github.com/s3ntin3l8/branchdam-agent/commit/e3c4825148aa361d0182e925bb37a1c28628b0f0))
* **selfupdate:** update the bundled ExifTool on Windows through self-update ([fa3e182](https://github.com/s3ntin3l8/branchdam-agent/commit/fa3e18278303a4abeb5bb494d2130f77c1cb301f))

## [1.26.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.25.0...v1.26.0) (2026-12-14)


### Features

* **ingest:** drop the kind prefix from a set folder under a {media_type} folder ([76c6daa](https://github.com/s3ntin3l8/branchdam-agent/commit/76c6daabf5870f04ba95bf375d1f726ea0e4021e))
* **tray:** don't rerun a recent integration sync on every tray restart ([e6c5d84](https://github.com/s3ntin3l8/branchdam-agent/commit/e6c5d840e0998c2f9568bbd46efb96dd6ec8825b))


### Bug Fixes

* **ingest:** accept a deduplicated upload whose BLAKE3 differs from the one sent ([a6939c0](https://github.com/s3ntin3l8/branchdam-agent/commit/a6939c0819f01d2f43cefe46ad2b6d9568a9a1a9))
* **tray:** never eject the parent drive for a Windows folder-mounted volume ([030b7ba](https://github.com/s3ntin3l8/branchdam-agent/commit/030b7ba4465197c111772e9aa89f57630db74f8b))

## [1.25.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.24.0...v1.25.0) (2026-12-14)


### Features

* **resolve:** resolve Luminar and Resolve paths from queue.db and content hash ([9f5e98b](https://github.com/s3ntin3l8/branchdam-agent/commit/9f5e98ba9d447b405f40667e45a380f45fd4be3f))


### Bug Fixes

* **config:** set the default card mount folder on existing macOS installs ([c6f132c](https://github.com/s3ntin3l8/branchdam-agent/commit/c6f132c9c1049d5bb8cf999b75b0dfd4a96523a2))
* **tray:** reload an open Settings window after the agent updates ([f382fe2](https://github.com/s3ntin3l8/branchdam-agent/commit/f382fe2225656783caa6ef4222625b2d2017e9ca))
* **tray:** wait for a detected folder that is not a mount point to stop changing before ingesting ([d7a4f32](https://github.com/s3ntin3l8/branchdam-agent/commit/d7a4f320beaa2b6593b296df9cf3dc0b1c7d1dda))

## [1.24.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.23.0...v1.24.0) (2026-12-13)


### Features

* **applephotos:** configure Apple Photos sync from tray Settings ([#466](https://github.com/s3ntin3l8/branchdam-agent/issues/466)) ([14e82ae](https://github.com/s3ntin3l8/branchdam-agent/commit/14e82aedda2e1d50352494ebd8fb93b12049e6c0))
* **config:** default ingest.cardRoots per platform in the starter config ([49e7859](https://github.com/s3ntin3l8/branchdam-agent/commit/49e7859bde51dd037067ef83b6370c6b4e623a34))
* **ingest:** keep a timelapse or panorama's camera folder and send it with uploads ([d61d256](https://github.com/s3ntin3l8/branchdam-agent/commit/d61d256756012fe85b0ddcf05603d9795a2858fe))
* **ingest:** render audio for {media_type} and place a paired .aac with its video ([cb9aeac](https://github.com/s3ntin3l8/branchdam-agent/commit/cb9aeac1443b295756da6551e6b2c0eba2007b5e))
* **tray:** show what's on a detected card in the import prompt ([999d991](https://github.com/s3ntin3l8/branchdam-agent/commit/999d991b8c7f74617e5d6eadd43aee3ac2d9be2d))


### Bug Fixes

* **ingest:** align capture dates, find ExifTool, and clean staging ([0ca2f91](https://github.com/s3ntin3l8/branchdam-agent/commit/0ca2f91f0f939a5d43ee81627e99964300a9926d))
* **tray:** only auto-eject a card path that is itself a mount point ([3bbf3e6](https://github.com/s3ntin3l8/branchdam-agent/commit/3bbf3e6bfe81607efa247b75da5f1e7a9679988e))
* **ui:** explain that a watch folder is where cards mount, not the card itself ([79bf637](https://github.com/s3ntin3l8/branchdam-agent/commit/79bf637d64ea1b1f66e20faae0858d6b7dc33676))

## [1.23.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.22.0...v1.23.0) (2026-12-10)


### Features

* **ingest:** report import progress to the server ([9d8b136](https://github.com/s3ntin3l8/branchdam-agent/commit/9d8b136716575c8eef104e85af95048fa939cf94))
* **ui:** full import status on the Overview ingest card ([0b43436](https://github.com/s3ntin3l8/branchdam-agent/commit/0b43436f62389101f2ca23ee5ae2bd5e237e2558))


### Bug Fixes

* **ui:** show number fields in the Advanced settings ([1a6e797](https://github.com/s3ntin3l8/branchdam-agent/commit/1a6e797e12fe6de12102de58acf0e4e934c712a9))

## [1.22.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.21.0...v1.22.0) (2026-12-08)


### Features

* **ingest:** support the {camera_make} naming token ([5eaffa7](https://github.com/s3ntin3l8/branchdam-agent/commit/5eaffa7656cc3f0d1568d45f6a3948a31f8f69bf))
* **ingest:** support the time, media type and lens naming tokens ([08ed5b2](https://github.com/s3ntin3l8/branchdam-agent/commit/08ed5b202d17e8a194c229c0893397812a1f9750))
* **ui:** overall ingest progress and correct tooltip ETA ([e74d5fb](https://github.com/s3ntin3l8/branchdam-agent/commit/e74d5fb008ddbdc179abfca1f16bb2409c0ffcdd))
* **ui:** show overall ingest progress and card position in the window ([a900871](https://github.com/s3ntin3l8/branchdam-agent/commit/a900871b863b1c5ed72c9177f6a8608587059f5d))


### Bug Fixes

* **ingest:** handle macOS duplicate names such as "x.SRT 2" ([9c8e7a5](https://github.com/s3ntin3l8/branchdam-agent/commit/9c8e7a5ad7cc8ec96a847092baf621bf80f77bff))
* **ingest:** read camera make and model from the QuickTime Encoder tag ([3041892](https://github.com/s3ntin3l8/branchdam-agent/commit/3041892ee4b9fed08cf82455c042c7d07b329b6d))
* **ingest:** stem-match _edit_N and macOS duplicate suffixes ([526e6fb](https://github.com/s3ntin3l8/branchdam-agent/commit/526e6fb18064636d32a474a7ba541efcff09278b))
* **ingest:** upload each sidecar with its master, also on cancel ([28498d4](https://github.com/s3ntin3l8/branchdam-agent/commit/28498d4e8472ad4fd198282c52128866ca946048))

## [1.21.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.20.0...v1.21.0) (2026-12-06)


### Features

* **ingest:** choose the target Tier-3 archive for uploads ([7f2affd](https://github.com/s3ntin3l8/branchdam-agent/commit/7f2affdcb81a893ae3a3ce59e926449fa983d840))
* **ingest:** make upload mode the default and choosable in Settings ([92e2126](https://github.com/s3ntin3l8/branchdam-agent/commit/92e2126ea0e56b460519cd317d9b8cbb1e180325))
* **ingest:** queue uploads when the server is unreachable ([a0d57d2](https://github.com/s3ntin3l8/branchdam-agent/commit/a0d57d2f68cb0a022f566e5d4441606f4478381b))
* **ui:** edit every config setting in the Settings window ([5ebd49f](https://github.com/s3ntin3l8/branchdam-agent/commit/5ebd49f3a05da7b914970552d5f8fc5aafacc8e4))
* **ui:** pick the server location for NAS mode path mappings ([ba47a71](https://github.com/s3ntin3l8/branchdam-agent/commit/ba47a714a41beb4fcbf408015dd663d54da1865e))
* **ui:** set the DaVinci Resolve scripts folder in the Settings window ([0ae3cae](https://github.com/s3ntin3l8/branchdam-agent/commit/0ae3caeb3766c9168672cc66acba137ac3f35c98))


### Bug Fixes

* **ingest:** resume an interrupted tus upload from the drain instead of restarting it ([951c5a7](https://github.com/s3ntin3l8/branchdam-agent/commit/951c5a727061f7b742f9d3fec24a6926b1c9d6ae))
* **tray:** apply archive-mode runner flags with the deferred engine swap ([1673e9f](https://github.com/s3ntin3l8/branchdam-agent/commit/1673e9f543ba0bccd6d105b4821f61e275b77aa8))
* **ui:** let the Tier-0 picker select a read-only Tier-0 location ([648aaf7](https://github.com/s3ntin3l8/branchdam-agent/commit/648aaf7285c0fbc8910fae407f9eff830b24cd81))
* **ui:** reach the tray at its bound status address after tray.statusAddr changes ([05a25c6](https://github.com/s3ntin3l8/branchdam-agent/commit/05a25c600867100d28929cd24ca708d9922bcd79))

## [1.20.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.19.0...v1.20.0) (2026-12-04)


### Features

* **applephotos:** link Live Photo stills to their video halves ([6e2b23b](https://github.com/s3ntin3l8/branchdam-agent/commit/6e2b23b33c1f56b7514a6fd4f07b8ff51d2379df))
* **applephotos:** link Photos edits to their originals (applephotos-sync) ([76b36f2](https://github.com/s3ntin3l8/branchdam-agent/commit/76b36f2c1f5d086a17a6e96d44592be7807b87d6))
* **branchdam:** tus 1.0.0 client for /api/v1/agent/uploads/tus ([29dde35](https://github.com/s3ntin3l8/branchdam-agent/commit/29dde35e86a29c4064ee6b7565e1ceb2902a9a3d))
* **ingest:** adopt tus resumable uploads for large files ([8a333aa](https://github.com/s3ntin3l8/branchdam-agent/commit/8a333aaa9ad58806951f8216c4755394ed3d74e2))
* **queue:** persist a tus upload URL per queue row ([97f2813](https://github.com/s3ntin3l8/branchdam-agent/commit/97f2813a75d98b6f0d4a64626604a333fd6f8f4d))


### Bug Fixes

* **ingest:** verify the local copy before accepting a queued single-request upload answered DEDUPLICATED ([#402](https://github.com/s3ntin3l8/branchdam-agent/issues/402)) ([29a7edb](https://github.com/s3ntin3l8/branchdam-agent/commit/29a7edb684af5238eede749e8e80675303f443b6))
* **ingest:** verify the local copy before accepting a tus upload resolved by hash ([#400](https://github.com/s3ntin3l8/branchdam-agent/issues/400)) ([de12121](https://github.com/s3ntin3l8/branchdam-agent/commit/de12121c1d8779898849dc4e1c313ff4b00fa0d9))
* **mcp:** resolve whole-tree detect-secrets findings ([365b8f7](https://github.com/s3ntin3l8/branchdam-agent/commit/365b8f7cf56f4566cf82e9a941fc78fb745353a5))
* **security:** move the pinned cosign release from v2.6.1 to v2.6.5 ([7384807](https://github.com/s3ntin3l8/branchdam-agent/commit/73848073509b1bbe30bb25e62ccdd6fe4a37f458))


### Performance Improvements

* **ingest:** pre-screen large uploads with check-content before tus ([e5c3b80](https://github.com/s3ntin3l8/branchdam-agent/commit/e5c3b80df435a006e8ccf3a9350e6d79d1c82c7b))

## [1.19.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.18.2...v1.19.0) (2026-11-26)


### Features

* **mcp:** branchdam-agent mcp stdio subcommand with read-only queue tools ([#377](https://github.com/s3ntin3l8/branchdam-agent/issues/377)) ([1af7bb7](https://github.com/s3ntin3l8/branchdam-agent/commit/1af7bb78d2e56b51502693d3631977ff5a0642cf))
* **mcp:** MCP action tools proxied through the tray API ([#379](https://github.com/s3ntin3l8/branchdam-agent/issues/379)) ([174c4b9](https://github.com/s3ntin3l8/branchdam-agent/commit/174c4b9aca0c1dd4889b76d3bdfe9dc4275b2741))

## [1.18.2](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.18.1...v1.18.2) (2026-11-24)


### Bug Fixes

* **deps:** bump Go toolchain to 1.26.11 and otel to 1.47.0 (govulncheck) ([#372](https://github.com/s3ntin3l8/branchdam-agent/issues/372)) ([f66fc48](https://github.com/s3ntin3l8/branchdam-agent/commit/f66fc4807c991472fbd7a032a325fa369efaa3bc))
* **deps:** bump golang.org/x/net to 0.62.0 for GO-2026-6860 and GO-2026-6866 ([#366](https://github.com/s3ntin3l8/branchdam-agent/issues/366)) ([a8f5615](https://github.com/s3ntin3l8/branchdam-agent/commit/a8f56156fe087eed87d95dfca5d93d55cccc0383))
* **deps:** move the Go toolchain to 1.26.10 for the stdlib advisory ([#351](https://github.com/s3ntin3l8/branchdam-agent/issues/351)) ([c281e2d](https://github.com/s3ntin3l8/branchdam-agent/commit/c281e2d4056a7d02eb81494c8576f3bf3ec99c94))
* **security:** remediate the 2026-10-20 audit findings ([13333e9](https://github.com/s3ntin3l8/branchdam-agent/commit/13333e999d7b9d85f61f5c72416c0399e251ab24))

## [1.18.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.18.0...v1.18.1) (2026-10-18)


### Bug Fixes

* **ui:** make the settings window layout coherent across panels ([#348](https://github.com/s3ntin3l8/branchdam-agent/issues/348)) ([113bba2](https://github.com/s3ntin3l8/branchdam-agent/commit/113bba2a0371fdcc263f49d99211dd2464a2145b))

## [1.18.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.17.0...v1.18.0) (2026-10-18)


### Features

* **ingest:** queue metered-deferred uploads for Drain ([#340](https://github.com/s3ntin3l8/branchdam-agent/issues/340)) ([3205fb5](https://github.com/s3ntin3l8/branchdam-agent/commit/3205fb5ddf1834a8772e3638b8c5eb55bd9ef154))
* **tray:** show queued uploads separately from submitted ([#345](https://github.com/s3ntin3l8/branchdam-agent/issues/345)) ([ce39b94](https://github.com/s3ntin3l8/branchdam-agent/commit/ce39b9403bcd2f3213d12313df40e16334a404d1))


### Bug Fixes

* **tray:** re-check the metered link before each queued upload ([#346](https://github.com/s3ntin3l8/branchdam-agent/issues/346)) ([d86366c](https://github.com/s3ntin3l8/branchdam-agent/commit/d86366cdfcdb453dfc9fc7b8ade80e7712bb1e00))

## [1.17.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.16.2...v1.17.0) (2026-10-17)


### Features

* **branchdam:** adopt rotated API keys from the handshake ([#323](https://github.com/s3ntin3l8/branchdam-agent/issues/323)) ([3bbe442](https://github.com/s3ntin3l8/branchdam-agent/commit/3bbe44206eaf53c1680f9390a4a3adef2c3a718a))


### Bug Fixes

* **branchdam:** classify errors by status and code; let failed rows be retried ([#296](https://github.com/s3ntin3l8/branchdam-agent/issues/296)) ([8624822](https://github.com/s3ntin3l8/branchdam-agent/commit/8624822152adcde0b8d78682dd0570c85256777d))
* **branchdam:** send telemetry and complete payload fields ([#317](https://github.com/s3ntin3l8/branchdam-agent/issues/317)) ([a406d4c](https://github.com/s3ntin3l8/branchdam-agent/commit/a406d4cf35422767730faca7a099b0647d8289b3))
* **config:** decide the placeholder on the read the rotation patch rewrites ([#325](https://github.com/s3ntin3l8/branchdam-agent/issues/325)) ([268056d](https://github.com/s3ntin3l8/branchdam-agent/commit/268056de8c0bc82004f3b2c4ebb42405c6885148))
* **config:** serialise settings saves and apply after ingest ([#311](https://github.com/s3ntin3l8/branchdam-agent/issues/311)) ([4f91b95](https://github.com/s3ntin3l8/branchdam-agent/commit/4f91b954ba6cb62b8f7c8a8b6561507477d20208))
* **deps:** bump Go toolchain to 1.26.9 and x/net to 0.60.0 ([#286](https://github.com/s3ntin3l8/branchdam-agent/issues/286)) ([b84bed1](https://github.com/s3ntin3l8/branchdam-agent/commit/b84bed1cdc052477dd26eaf9337491c838a6fb40))
* **ingest:** detect offline resume by content, not source path ([#292](https://github.com/s3ntin3l8/branchdam-agent/issues/292)) ([50d2b7d](https://github.com/s3ntin3l8/branchdam-agent/commit/50d2b7d71bc892f0515e9f3937e8b73387a82498))
* **ingest:** make online ingest durable and cancellable ([#300](https://github.com/s3ntin3l8/branchdam-agent/issues/300)) ([1a54942](https://github.com/s3ntin3l8/branchdam-agent/commit/1a5494207200a4767a9d0293c630e75d2b7ae1b2))
* **ingest:** never delete a file at a final destination name ([#293](https://github.com/s3ntin3l8/branchdam-agent/issues/293)) ([0b4bc22](https://github.com/s3ntin3l8/branchdam-agent/commit/0b4bc22ba6755b3e5d755656c44375f6ca376de1))
* **ingest:** skip OS metadata directories and keep partial results on walk errors ([#298](https://github.com/s3ntin3l8/branchdam-agent/issues/298)) ([fc65d12](https://github.com/s3ntin3l8/branchdam-agent/commit/fc65d12a31d7f9a8e36629ca4e846be49dbb3085))
* **ingest:** use the fast-hash pre-screen and stop re-reading the card ([#304](https://github.com/s3ntin3l8/branchdam-agent/issues/304)) ([efbac14](https://github.com/s3ntin3l8/branchdam-agent/commit/efbac14614b63d3e58bd8d1549a00ee5c0df0822))
* **prune:** require server hash to equal the local hash ([#306](https://github.com/s3ntin3l8/branchdam-agent/issues/306)) ([9d6f2fd](https://github.com/s3ntin3l8/branchdam-agent/commit/9d6f2fdba76abd7afa7f3e1a4ac9907cad47a128))
* **queue:** archive-copy parity, terminal states and row GC ([#302](https://github.com/s3ntin3l8/branchdam-agent/issues/302)) ([8a4df4c](https://github.com/s3ntin3l8/branchdam-agent/commit/8a4df4cff79bdf8d7ccbb707a2b6112de1252b05))
* **selfupdate:** all-or-nothing multi-target apply with a rollback label that always matches ([#313](https://github.com/s3ntin3l8/branchdam-agent/issues/313)) ([3e0fbb0](https://github.com/s3ntin3l8/branchdam-agent/commit/3e0fbb06c062c36eb68fa7f79f328b9fb2aa6ef4))
* **tray:** scope Ingest now and auto-eject to detected card volumes ([#294](https://github.com/s3ntin3l8/branchdam-agent/issues/294)) ([f1a846c](https://github.com/s3ntin3l8/branchdam-agent/commit/f1a846c6c57eeedadd793a5ae112f3bee9fee358))
* **tray:** status-server Host check, live tooltip, off-loop metered probe, resume offers present cards ([#315](https://github.com/s3ntin3l8/branchdam-agent/issues/315)) ([44143bb](https://github.com/s3ntin3l8/branchdam-agent/commit/44143bb49c48cd2b9a169365b1ed5d5940356fa7))
* **upload:** stream the card once, send its hash, drop the 30s request cap ([#309](https://github.com/s3ntin3l8/branchdam-agent/issues/309)) ([18407cc](https://github.com/s3ntin3l8/branchdam-agent/commit/18407cc35ff63cf3835f178d3510370af3fab41c))
* **windows:** detect removable drives, eject safely, verify unbuffered ([#321](https://github.com/s3ntin3l8/branchdam-agent/issues/321)) ([e9d0ad1](https://github.com/s3ntin3l8/branchdam-agent/commit/e9d0ad1e884f83a99c565d6303d7756b787d0181))

## [1.16.2](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.16.1...v1.16.2) (2026-09-28)


### Bug Fixes

* **ui:** accept platform-specific confirmation in ConfirmApplyUpdate ([#280](https://github.com/s3ntin3l8/branchdam-agent/issues/280)) ([eca46ed](https://github.com/s3ntin3l8/branchdam-agent/commit/eca46eda22e418bb25a3552fdb1aae1d641e3ec2))

## [1.16.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.16.0...v1.16.1) (2026-09-27)


### Bug Fixes

* **windows:** parse root-path pairing deep links ([#278](https://github.com/s3ntin3l8/branchdam-agent/issues/278)) ([6cee17a](https://github.com/s3ntin3l8/branchdam-agent/commit/6cee17a58710022272d4a0f338ae742c8c7d9851))

## [1.16.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.15.4...v1.16.0) (2026-09-27)


### Features

* **ui,tray:** graduate uploadStream/queueDbPath read access, implement working-copy disk usage ([#277](https://github.com/s3ntin3l8/branchdam-agent/issues/277)) ([4b30352](https://github.com/s3ntin3l8/branchdam-agent/commit/4b3035252d37cda3b9a7c663d76378cf06138f50))
* **ui:** overview panel, per-field guidance, and layout polish ([#275](https://github.com/s3ntin3l8/branchdam-agent/issues/275)) ([be02431](https://github.com/s3ntin3l8/branchdam-agent/commit/be02431f6b28c97afa42606f9af46f9dfa7eaf5e))

## [1.15.4](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.15.3...v1.15.4) (2026-09-26)


### Bug Fixes

* honest pairing errors and refresh the settings form after out-of-band pairing ([#271](https://github.com/s3ntin3l8/branchdam-agent/issues/271)) ([60b0abf](https://github.com/s3ntin3l8/branchdam-agent/commit/60b0abffb67d3aef93b23218bc1a13d5042696e7))

## [1.15.3](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.15.2...v1.15.3) (2026-09-26)


### Bug Fixes

* **tray:** handle branchdam:// deep links via Apple Event on macOS ([#268](https://github.com/s3ntin3l8/branchdam-agent/issues/268)) ([a3162b6](https://github.com/s3ntin3l8/branchdam-agent/commit/a3162b635ed13bf7ffea624a88e2ae8ad7f8ba99))
* **windows:** register branchdam:// protocol and confirm deep-link pairing ([#269](https://github.com/s3ntin3l8/branchdam-agent/issues/269)) ([9836a37](https://github.com/s3ntin3l8/branchdam-agent/commit/9836a37fe14b8795c3dfc28ed9b0c0bc10819c76))

## [1.15.2](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.15.1...v1.15.2) (2026-09-25)


### Bug Fixes

* **config:** Patch creates a missing config.yaml so deep-link pairing works on fresh machines ([a54f8ce](https://github.com/s3ntin3l8/branchdam-agent/commit/a54f8cef72eb91e0c52d84cc966c68f56b7516d2))

## [1.15.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.15.0...v1.15.1) (2026-09-24)


### Bug Fixes

* accept base64 cosign .cert and publish raw PEM sidecars ([#264](https://github.com/s3ntin3l8/branchdam-agent/issues/264)) ([1e0a38d](https://github.com/s3ntin3l8/branchdam-agent/commit/1e0a38d926bead15ad42d2aa73685da3ed4c1860))

## [1.15.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.14.3...v1.15.0) (2026-09-22)


### Features

* **pairing:** support deep-link protocol launch and UI pairing ([d7db21e](https://github.com/s3ntin3l8/branchdam-agent/commit/d7db21eb7e3f9991d851c05ae8f2fadb1376d826))

## [1.14.3](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.14.2...v1.14.3) (2026-09-21)


### Bug Fixes

* prevent log injection in tray diagnostics ([#255](https://github.com/s3ntin3l8/branchdam-agent/issues/255)) ([3858f02](https://github.com/s3ntin3l8/branchdam-agent/commit/3858f02b6e82c911c7137aeedf3f75abac66021d))
* prevent start-on-login log injection ([#259](https://github.com/s3ntin3l8/branchdam-agent/issues/259)) ([3ecac5e](https://github.com/s3ntin3l8/branchdam-agent/commit/3ecac5e949db354fc238cd1e1da57fa69d6ae414))
* prevent start-on-login log injection ([#260](https://github.com/s3ntin3l8/branchdam-agent/issues/260)) ([864df69](https://github.com/s3ntin3l8/branchdam-agent/commit/864df69a585a4827875dc1ed9dbd23fd0cc7e564))
* quote start-on-login log errors ([#258](https://github.com/s3ntin3l8/branchdam-agent/issues/258)) ([2a06697](https://github.com/s3ntin3l8/branchdam-agent/commit/2a066977713df7b67e056a5878507dd5fd403edc))
* sanitize start-on-login log errors ([#257](https://github.com/s3ntin3l8/branchdam-agent/issues/257)) ([ddf4459](https://github.com/s3ntin3l8/branchdam-agent/commit/ddf44596a42167cd3fab6daf24f37c2a443e79b4))

## [1.14.2](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.14.1...v1.14.2) (2026-09-20)


### Bug Fixes

* make macOS self-update reliable ([c320307](https://github.com/s3ntin3l8/branchdam-agent/commit/c3203071ec2ca4e9cf9621058fbeea3c57824905))

## [1.14.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.14.0...v1.14.1) (2026-09-20)


### Bug Fixes

* repair macOS DMG build ([843c19b](https://github.com/s3ntin3l8/branchdam-agent/commit/843c19b03738a3427f570d7334e19ecd061fe18b))

## [1.14.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.13.0...v1.14.0) (2026-09-20)


### Features

* polish tray icon, status text, settings UI, and DMG installer ([#247](https://github.com/s3ntin3l8/branchdam-agent/issues/247)) ([79b9ec6](https://github.com/s3ntin3l8/branchdam-agent/commit/79b9ec69acdd99b75b9a3e3b7d9ceb00804fe89f))

## [1.13.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.12.1...v1.13.0) (2026-09-19)


### Features

* **agent:** branchdam-agent pair &lt;url&gt; persists paired credentials ([5d5f85f](https://github.com/s3ntin3l8/branchdam-agent/commit/5d5f85f02a556902c9686d923f60818a162e3055))
* **agent:** branchdam-agent pair &lt;url&gt; persists paired credentials ([#243](https://github.com/s3ntin3l8/branchdam-agent/issues/243)) ([64c1541](https://github.com/s3ntin3l8/branchdam-agent/commit/64c154129785b0e946ed0df66bdbcfbc2513e76b))

## [1.12.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.12.0...v1.12.1) (2026-09-17)


### Bug Fixes

* **branchdam-agent:** agent silently drops the server's key-rotation handshake hint ([24d0b2d](https://github.com/s3ntin3l8/branchdam-agent/commit/24d0b2d8f7dbd86eb5a4239eae147f4cf11e3e7a))
* **branchdam,agent:** agent's handshake pathMappings field is dead code -- server never sends it ([dfacedb](https://github.com/s3ntin3l8/branchdam-agent/commit/dfacedba4c54ad5997d9afcc7376594d3a4d34c2))

## [1.12.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.11.0...v1.12.0) (2026-09-17)


### Features

* **ui,tray:** add on-demand "Check for updates now" button ([#233](https://github.com/s3ntin3l8/branchdam-agent/issues/233)) ([e2f20be](https://github.com/s3ntin3l8/branchdam-agent/commit/e2f20bec8852faee406f10e92119d32efa0c00c1))
* **ui:** adopt server's semantic style tokens and fix field alignment ([#230](https://github.com/s3ntin3l8/branchdam-agent/issues/230)) ([f7baffb](https://github.com/s3ntin3l8/branchdam-agent/commit/f7baffb9c7c2ea3efc9da9da3c09f7d91943f1e4))
* **ui:** hide integration detail settings and status when disabled ([#232](https://github.com/s3ntin3l8/branchdam-agent/issues/232)) ([071db7c](https://github.com/s3ntin3l8/branchdam-agent/commit/071db7c635525029a46c5c2406e3afecf7fbec36))
* **ui:** structured watch-folders/extensions/path-mappings editors ([#231](https://github.com/s3ntin3l8/branchdam-agent/issues/231)) ([067e593](https://github.com/s3ntin3l8/branchdam-agent/commit/067e59312362cd4816c38da6c9b380adf6778152))

## [1.11.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.10.0...v1.11.0) (2026-09-16)


### Features

* restructure the window into a nav-pane of paired settings/status categories ([#227](https://github.com/s3ntin3l8/branchdam-agent/issues/227)) ([009f0fc](https://github.com/s3ntin3l8/branchdam-agent/commit/009f0fc3c5ec6b4da4f6645cf04e9a3e2790f76c))
* **tray,ui:** surface missing setup fields and add server connection check ([#228](https://github.com/s3ntin3l8/branchdam-agent/issues/228)) ([add59f2](https://github.com/s3ntin3l8/branchdam-agent/commit/add59f229267ac9e028da7c1db60fcd18ee3475b))

## [1.10.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.9.0...v1.10.0) (2026-09-16)


### Features

* rethink the tray and window settings UX ([#223](https://github.com/s3ntin3l8/branchdam-agent/issues/223)) ([39c0f75](https://github.com/s3ntin3l8/branchdam-agent/commit/39c0f75debcd13365f08de841dace9878241d801))


### Bug Fixes

* **ui:** render the integration's friendly Title in the Settings form ([#225](https://github.com/s3ntin3l8/branchdam-agent/issues/225)) ([3cfa354](https://github.com/s3ntin3l8/branchdam-agent/commit/3cfa354acdadc6dbbd05853ce85425dc00d791b8)), closes [#221](https://github.com/s3ntin3l8/branchdam-agent/issues/221)

## [1.9.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.8.0...v1.9.0) (2026-09-16)


### Features

* **resolve:** reconcile complete database snapshots ([#213](https://github.com/s3ntin3l8/branchdam-agent/issues/213)) ([d200128](https://github.com/s3ntin3l8/branchdam-agent/commit/d200128ca98d88ab919ff7e410a66e13ef8232d1))


### Bug Fixes

* repair v1.8.0 Wails UI, tray duplicate menu entry, and release asset naming ([9b8ca6e](https://github.com/s3ntin3l8/branchdam-agent/commit/9b8ca6ed0607c2c232c9750a7e21d4f7c2163014))

## [1.8.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.7.0...v1.8.0) (2026-09-16)


### Features

* **packaging:** ship the UI binary in both installers (Track 3f) ([#214](https://github.com/s3ntin3l8/branchdam-agent/issues/214)) ([30e18c3](https://github.com/s3ntin3l8/branchdam-agent/commit/30e18c3393511d20e581e550e0ce19e5dc842beb))
* **ui:** wire "Open branchDAM" and slim the tray's Settings/Integrations menus ([#211](https://github.com/s3ntin3l8/branchdam-agent/issues/211)) ([#218](https://github.com/s3ntin3l8/branchdam-agent/issues/218)) ([c8c3ebb](https://github.com/s3ntin3l8/branchdam-agent/commit/c8c3ebb4103a9f9c50cc7429c6cc417d810ad8cf))
* **ui:** wire Integrations/Hooks actions into the Wails window (Track 3e) ([#216](https://github.com/s3ntin3l8/branchdam-agent/issues/216)) ([5cbc618](https://github.com/s3ntin3l8/branchdam-agent/commit/5cbc618551c56fb7dc6cb7edfae5f5e934b24eac))

## [1.7.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.6.0...v1.7.0) (2026-09-16)


### Features

* **tray:** add non-interactive Settings.SetString and integration-path/rewrite setters ([#209](https://github.com/s3ntin3l8/branchdam-agent/issues/209)) ([6cd1574](https://github.com/s3ntin3l8/branchdam-agent/commit/6cd157449f6f545ee4f620d434e643401422a0e0))
* **tray:** harden the loopback status-server API with actions and auth ([#206](https://github.com/s3ntin3l8/branchdam-agent/issues/206)) ([db4aa50](https://github.com/s3ntin3l8/branchdam-agent/commit/db4aa50c0e350f484c2b886fd455e531dd0ed81f))
* **ui:** add a Settings section to the Wails app UI ([#210](https://github.com/s3ntin3l8/branchdam-agent/issues/210)) ([330e9e6](https://github.com/s3ntin3l8/branchdam-agent/commit/330e9e6a42d9d21232b095308b9d24349c30833d))
* **ui:** add cmd/branchdam-agent-ui, a native status window (Wails v2) ([#207](https://github.com/s3ntin3l8/branchdam-agent/issues/207)) ([20f928a](https://github.com/s3ntin3l8/branchdam-agent/commit/20f928ab205f3e40a0edaf09b976f317953aa3da))


### Bug Fixes

* **macos:** ad-hoc sign the app bundle and ship a .dmg with an icon ([#200](https://github.com/s3ntin3l8/branchdam-agent/issues/200)) ([d65b1d9](https://github.com/s3ntin3l8/branchdam-agent/commit/d65b1d9d23bca346213ef1ff3b599438f9f9601d))
* **windows:** harden the NSIS installer ([#202](https://github.com/s3ntin3l8/branchdam-agent/issues/202)) ([70537c2](https://github.com/s3ntin3l8/branchdam-agent/commit/70537c21f8c00b0ce0555e5e2bbac8785c7e5b90))

## [1.6.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.5.0...v1.6.0) (2026-09-15)


### Features

* **agent:** wire Resolve auto-discovery and sync persistence ([#198](https://github.com/s3ntin3l8/branchdam-agent/issues/198)) ([068de8f](https://github.com/s3ntin3l8/branchdam-agent/commit/068de8fd2abc9dedcdd7513581555b819816d1cd))
* DaVinci Resolve Project Server database watcher ([#187](https://github.com/s3ntin3l8/branchdam-agent/issues/187)) ([3245c42](https://github.com/s3ntin3l8/branchdam-agent/commit/3245c429b4e71942ac48e0196fb185ed6090f78f))
* **resolve:** add change-aware polling with delta detection ([#196](https://github.com/s3ntin3l8/branchdam-agent/issues/196)) ([b2c3c28](https://github.com/s3ntin3l8/branchdam-agent/commit/b2c3c288e2b3e2e25206f1a8e823d784192c74c1))
* **resolve:** add DaVinci Resolve database auto-discovery ([#194](https://github.com/s3ntin3l8/branchdam-agent/issues/194)) ([ee92454](https://github.com/s3ntin3l8/branchdam-agent/commit/ee92454760b837d9a78da657c5d3a0143b4a7f35))
* **resolve:** emit virtual nodes and PROJECT_SIDECAR edges (v2) ([451ee20](https://github.com/s3ntin3l8/branchdam-agent/commit/451ee20ae9bea866e614a43f8ab218c65821b341))
* **resolve:** emit virtual nodes and PROJECT_SIDECAR edges (v2) ([#190](https://github.com/s3ntin3l8/branchdam-agent/issues/190)) ([4610d26](https://github.com/s3ntin3l8/branchdam-agent/commit/4610d26f11c0cf45a2d1b899da8c39ee7ba4e437))
* **runtime:** add Resolve membership fields to persisted state ([#195](https://github.com/s3ntin3l8/branchdam-agent/issues/195)) ([55bb837](https://github.com/s3ntin3l8/branchdam-agent/commit/55bb8371d6dc38e18b026f4f18a7319b4e50ed61))
* **tray:** add sync save callback with data-race protection ([#197](https://github.com/s3ntin3l8/branchdam-agent/issues/197)) ([b6ed380](https://github.com/s3ntin3l8/branchdam-agent/commit/b6ed380540104e8cbecb3e7c462512903ef6863c))
* **tray:** add timeout submenu and path rewrites editor to integration menus ([#188](https://github.com/s3ntin3l8/branchdam-agent/issues/188)) ([d1c1649](https://github.com/s3ntin3l8/branchdam-agent/commit/d1c164967d31b74e2ce0dfbad13f7ebaba81462f))
* Windows NSIS installer and one-click tray setup ([#185](https://github.com/s3ntin3l8/branchdam-agent/issues/185)) ([215b299](https://github.com/s3ntin3l8/branchdam-agent/commit/215b299f25977e652da3e0f6faf4416d97bda0be))


### Bug Fixes

* make desktop releases deployable ([#189](https://github.com/s3ntin3l8/branchdam-agent/issues/189)) ([fee4fe6](https://github.com/s3ntin3l8/branchdam-agent/commit/fee4fe6d36f4703a5370096d97b1a0fd13f3148a))

## [1.5.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.4.0...v1.5.0) (2026-09-11)


### Features

* **branchdam:** add EventUUID for transport-level idempotency ([#182](https://github.com/s3ntin3l8/branchdam-agent/issues/182)) ([234af29](https://github.com/s3ntin3l8/branchdam-agent/commit/234af297e9f4db660b38fd1334d22385dd5c0a07))
* **branchdam:** add scratch telemetry client and source path hash header ([#178](https://github.com/s3ntin3l8/branchdam-agent/issues/178)) ([e755544](https://github.com/s3ntin3l8/branchdam-agent/commit/e75554430407b205794392d7dbf44318e479b522))


### Bug Fixes

* **ci:** grant id-token to release-binaries caller, drop prerelease flag ([#169](https://github.com/s3ntin3l8/branchdam-agent/issues/169)) ([2c822ef](https://github.com/s3ntin3l8/branchdam-agent/commit/2c822ef3d683ea8ed089fbcff2820624c06f986e))
* **ci:** grant issues: write to release-please job for PR labeling ([#170](https://github.com/s3ntin3l8/branchdam-agent/issues/170)) ([ffe1380](https://github.com/s3ntin3l8/branchdam-agent/commit/ffe13807db42226f198140b8fd83a3fd547ef6b4))
* **ci:** skip github release for v1.4.0, create out-of-band ([#171](https://github.com/s3ntin3l8/branchdam-agent/issues/171)) ([db640a8](https://github.com/s3ntin3l8/branchdam-agent/commit/db640a807706c50cc509e4eab38a041389635265))
* exclude bot-authored PRs by author, not actor; correct guard comment ([#176](https://github.com/s3ntin3l8/branchdam-agent/issues/176)) ([547c5d2](https://github.com/s3ntin3l8/branchdam-agent/commit/547c5d2a6921025a3fcb4136e483233b1d3e6369))

## [1.4.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.3.0...v1.4.0) (2026-09-02)


### Features

* **ingest:** skip OS metadata and apply AllowedExtensions filter ([#100](https://github.com/s3ntin3l8/branchdam-agent/issues/100)) ([#127](https://github.com/s3ntin3l8/branchdam-agent/issues/127)) ([dfe93da](https://github.com/s3ntin3l8/branchdam-agent/commit/dfe93dabef5b97ba9d750054437d307b720787ea))
* **queue:** add status-column index + schema migration seam ([#106](https://github.com/s3ntin3l8/branchdam-agent/issues/106)) ([#119](https://github.com/s3ntin3l8/branchdam-agent/issues/119)) ([0ebfba5](https://github.com/s3ntin3l8/branchdam-agent/commit/0ebfba58821d38390015a6e7b6418ff8e0415fe9))
* **tray/settings:** make ingest.cardRoots editable from Settings + live Detector restart ([#78](https://github.com/s3ntin3l8/branchdam-agent/issues/78)) ([#133](https://github.com/s3ntin3l8/branchdam-agent/issues/133)) ([0e3baee](https://github.com/s3ntin3l8/branchdam-agent/commit/0e3baeeeedfdf58498fd931ccc21e421eee74237))
* **tray:** expose missing config fields in settings menu ([#110](https://github.com/s3ntin3l8/branchdam-agent/issues/110)) ([#132](https://github.com/s3ntin3l8/branchdam-agent/issues/132)) ([9e09f61](https://github.com/s3ntin3l8/branchdam-agent/commit/9e09f6183d4ed561334ce080c85680adfc68a005))
* **tray:** surface handshake/in-flight status on status page ([#109](https://github.com/s3ntin3l8/branchdam-agent/issues/109)) ([#123](https://github.com/s3ntin3l8/branchdam-agent/issues/123)) ([22dd00c](https://github.com/s3ntin3l8/branchdam-agent/commit/22dd00c6b62c4b47e13684aad5700e4abef20d9f))


### Bug Fixes

* **autostart:** JSON-encode args to sidecar file to prevent injection ([#98](https://github.com/s3ntin3l8/branchdam-agent/issues/98)) ([#124](https://github.com/s3ntin3l8/branchdam-agent/issues/124)) ([92833fd](https://github.com/s3ntin3l8/branchdam-agent/commit/92833fddb2ed63e4326f92fc8e212dda2fea466a))
* **config:** validate Server.BaseURL scheme and loopback policy ([#96](https://github.com/s3ntin3l8/branchdam-agent/issues/96)) ([#125](https://github.com/s3ntin3l8/branchdam-agent/issues/125)) ([2a7d415](https://github.com/s3ntin3l8/branchdam-agent/commit/2a7d415ea9535b0e9e40875ad687f534d87e4bef))
* **config:** warn on world-readable config.yaml with apiKey ([#97](https://github.com/s3ntin3l8/branchdam-agent/issues/97)) ([#126](https://github.com/s3ntin3l8/branchdam-agent/issues/126)) ([5b13f7a](https://github.com/s3ntin3l8/branchdam-agent/commit/5b13f7ac1d102edcaee741c452f77ef8aecaab96))
* **ingest:** add FastHash budget and short-circuit to collision loop ([#105](https://github.com/s3ntin3l8/branchdam-agent/issues/105)) ([#129](https://github.com/s3ntin3l8/branchdam-agent/issues/129)) ([19712be](https://github.com/s3ntin3l8/branchdam-agent/commit/19712be6ac07e639ba8f492a72b7a0ff587e8ebe))
* **ingest:** fsync parent directories after DualWrite ([#117](https://github.com/s3ntin3l8/branchdam-agent/issues/117)) ([a7476bf](https://github.com/s3ntin3l8/branchdam-agent/commit/a7476bf3af7b43de17cd306a242930c15014b9ad)), closes [#101](https://github.com/s3ntin3l8/branchdam-agent/issues/101)
* **ingest:** log os.Chtimes failures instead of silently swallowing ([#103](https://github.com/s3ntin3l8/branchdam-agent/issues/103)) ([#130](https://github.com/s3ntin3l8/branchdam-agent/issues/130)) ([92ef22c](https://github.com/s3ntin3l8/branchdam-agent/commit/92ef22c2d8a359ddf79a72a0e24fe08cb02b6429))
* **ingest:** restrict verify fallback to EINVAL/EOPNOTSUPP only ([#102](https://github.com/s3ntin3l8/branchdam-agent/issues/102)) ([#122](https://github.com/s3ntin3l8/branchdam-agent/issues/122)) ([cb8213b](https://github.com/s3ntin3l8/branchdam-agent/commit/cb8213b13cc0d0572f4dd6d0ddcdb2a30f3dd353))
* **ingest:** strip .. and bare . in sanitizeSegment ([#99](https://github.com/s3ntin3l8/branchdam-agent/issues/99)) ([#128](https://github.com/s3ntin3l8/branchdam-agent/issues/128)) ([cc407db](https://github.com/s3ntin3l8/branchdam-agent/commit/cc407dbc4788083940adb628e0d790be53cce86d))
* **test:** skip parity test on dirty server checkout ([#116](https://github.com/s3ntin3l8/branchdam-agent/issues/116)) ([f4157af](https://github.com/s3ntin3l8/branchdam-agent/commit/f4157afc07a2985d71f84979d9a98de13b719b50)), closes [#113](https://github.com/s3ntin3l8/branchdam-agent/issues/113)

## [1.3.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.2.0...v1.3.0) (2026-08-29)


### Features

* **ingest:** synchronize naming template from server handshake and support POST /api/v1/agent/upload ([#74](https://github.com/s3ntin3l8/branchdam-agent/issues/74)) ([e554055](https://github.com/s3ntin3l8/branchdam-agent/commit/e5540555e7dfc20309f5a93f3f9bbd4ff05a361b)), closes [#71](https://github.com/s3ntin3l8/branchdam-agent/issues/71)

## [1.2.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.1.1...v1.2.0) (2026-08-29)


### Features

* **config:** add integrations config schema for tray-configurable catalog sync ([#62](https://github.com/s3ntin3l8/branchdam-agent/issues/62)) ([de79a41](https://github.com/s3ntin3l8/branchdam-agent/commit/de79a4126b7b036ab45d3e0972b321087a3a5fea))
* **luminar:** luminar-sync reads integrations config for -catalog/-node-index ([#63](https://github.com/s3ntin3l8/branchdam-agent/issues/63)) ([b133520](https://github.com/s3ntin3l8/branchdam-agent/commit/b133520dfa7ab9b8473e1ee299f912e2992689ff))
* **resolve:** render-hook installer (embed, detect, install) ([#67](https://github.com/s3ntin3l8/branchdam-agent/issues/67)) ([36696f7](https://github.com/s3ntin3l8/branchdam-agent/commit/36696f76bb42e3b3cee93917219a7d8a293226d5))
* **tray:** draw the b-node monogram as the tray icon ([#51](https://github.com/s3ntin3l8/branchdam-agent/issues/51)) ([f740d35](https://github.com/s3ntin3l8/branchdam-agent/commit/f740d35b246aa233dec844269b3415d873acebbd))
* **tray:** integration syncer execution seam (Runner, scheduler, no menu) ([#64](https://github.com/s3ntin3l8/branchdam-agent/issues/64)) ([22f2f53](https://github.com/s3ntin3l8/branchdam-agent/commit/22f2f530eaeb17e49356cf926cb3a64878f56543))
* **tray:** Integrations settings menu ([#66](https://github.com/s3ntin3l8/branchdam-agent/issues/66)) ([e98e516](https://github.com/s3ntin3l8/branchdam-agent/commit/e98e5167b3e88e3bb795bb52cc49a85d640cfa20))
* **tray:** wire Resolve hook Install/Reveal menu items ([#70](https://github.com/s3ntin3l8/branchdam-agent/issues/70)) ([9c061af](https://github.com/s3ntin3l8/branchdam-agent/commit/9c061afb64a3ac8b80a55d778af619d66828faee))


### Bug Fixes

* **tray:** dialog file picker + close validate*Change allowlist gap ([#65](https://github.com/s3ntin3l8/branchdam-agent/issues/65)) ([9b710ab](https://github.com/s3ntin3l8/branchdam-agent/commit/9b710ab17772fbc61518b8729c9da3502c82be4f))

## [1.1.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.1.0...v1.1.1) (2026-08-28)


### Bug Fixes

* **luminar:** rebuild catalog reader against a real Luminar Neo schema ([#49](https://github.com/s3ntin3l8/branchdam-agent/issues/49)) ([df5b27a](https://github.com/s3ntin3l8/branchdam-agent/commit/df5b27a478c37501d82acbf47681096c33d287e4))

## [1.1.0](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.0.1...v1.1.0) (2026-08-28)


### Features

* checksum-verified self-update, install-and-restart, macOS .app bundle ([#29](https://github.com/s3ntin3l8/branchdam-agent/issues/29)) ([12557bc](https://github.com/s3ntin3l8/branchdam-agent/commit/12557bc7dd763cad31c3f66f2873bd77dcebbd5b))
* **ci:** add Hermes automated PR review workflow ([#37](https://github.com/s3ntin3l8/branchdam-agent/issues/37)) ([4231e90](https://github.com/s3ntin3l8/branchdam-agent/commit/4231e90f3d952f2f7faa62bf69cbba1e297db8ac))
* **config:** surgical config write-back, path discovery, and validation ([#36](https://github.com/s3ntin3l8/branchdam-agent/issues/36)) ([d3ccf3f](https://github.com/s3ntin3l8/branchdam-agent/commit/d3ccf3f74ab93e2467b7ada58cf518be5a448a58))
* **queue,ingest:** add queue.Counts aggregate and byte-progress plumbing ([#39](https://github.com/s3ntin3l8/branchdam-agent/issues/39)) ([f70cd38](https://github.com/s3ntin3l8/branchdam-agent/commit/f70cd38f6429dd7cf62310795ffe769b22baa7b6))
* **selfupdate:** add rollback support, hardware-verification checklist ([#44](https://github.com/s3ntin3l8/branchdam-agent/issues/44)) ([d3704c5](https://github.com/s3ntin3l8/branchdam-agent/commit/d3704c52d0bf02eb9cc02decdb1b4033c366deab))
* **tray:** real native settings menu ([#41](https://github.com/s3ntin3l8/branchdam-agent/issues/41)) ([eeb9cc1](https://github.com/s3ntin3l8/branchdam-agent/commit/eeb9cc1844cbf5e7920b925c0e05ca0d913bc638))
* **tray:** real offline-queue status readout and drain/prune timers ([#42](https://github.com/s3ntin3l8/branchdam-agent/issues/42)) ([89841d0](https://github.com/s3ntin3l8/branchdam-agent/commit/89841d013f7f952cf145b19c0dd7fdb7fdb33a54))
* **tray:** work out of the box -- startup diagnostics, first-run setup ([#38](https://github.com/s3ntin3l8/branchdam-agent/issues/38)) ([dc7a80c](https://github.com/s3ntin3l8/branchdam-agent/commit/dc7a80c9ed9ac734038c81a6b4c9cf1e9bbfd2b8))

## [1.0.1](https://github.com/s3ntin3l8/branchdam-agent/compare/v1.0.0...v1.0.1) (2026-08-27)


### Bug Fixes

* **ci:** publish release binaries from the release-please run ([#26](https://github.com/s3ntin3l8/branchdam-agent/issues/26)) ([0620ce2](https://github.com/s3ntin3l8/branchdam-agent/commit/0620ce25ee2a23978e398f57a44b2b1edcbe8432))

## 1.0.0 (2026-08-22)


### Features

* **ingest:** SD-card dual-copy writer, verified hashing, headless ingest core ([#10](https://github.com/s3ntin3l8/branchdam-agent/issues/10)) ([ea5cbe0](https://github.com/s3ntin3l8/branchdam-agent/commit/ea5cbe0c43bcae83956ae7f0b68649801caa5625)), closes [#2](https://github.com/s3ntin3l8/branchdam-agent/issues/2)
* **ingest:** unbuffered verify (F_NOCACHE/FILE_FLAG_NO_BUFFERING) on macOS/Windows ([#22](https://github.com/s3ntin3l8/branchdam-agent/issues/22)) ([8b8dab7](https://github.com/s3ntin3l8/branchdam-agent/commit/8b8dab7601410b4ab6badfe57a4564e62e2f751b))
* **luminar:** read-only catalog.db reader emitting Tier-2 DERIVED_FROM edges ([#9](https://github.com/s3ntin3l8/branchdam-agent/issues/9)) ([920cdcd](https://github.com/s3ntin3l8/branchdam-agent/commit/920cdcda75ad883ec9c0fd1cae89257458f17984)), closes [#6](https://github.com/s3ntin3l8/branchdam-agent/issues/6)
* **prune,branchdam:** add `prune` -- delete a verified file's LocalEditRoot mirror ([#24](https://github.com/s3ntin3l8/branchdam-agent/issues/24)) ([84b8768](https://github.com/s3ntin3l8/branchdam-agent/commit/84b876816d83ffd6daa47df9898d6c1050df7cbd))
* **queue:** offline queue.db and Tier-0/Tier-3 rebase handoff ([#13](https://github.com/s3ntin3l8/branchdam-agent/issues/13)) ([52ba766](https://github.com/s3ntin3l8/branchdam-agent/commit/52ba76685d2c790b83f45c5b8030e97abdc1c53b)), closes [#4](https://github.com/s3ntin3l8/branchdam-agent/issues/4)
* repo scaffold + branchDAM REST client + preflight ([#8](https://github.com/s3ntin3l8/branchdam-agent/issues/8)) ([be094b1](https://github.com/s3ntin3l8/branchdam-agent/commit/be094b18be8b8a6038c507216009ad40a1b0b28a))
* **resolve:** DaVinci Resolve post-render .dam.json hook ([#7](https://github.com/s3ntin3l8/branchdam-agent/issues/7)) ([2541398](https://github.com/s3ntin3l8/branchdam-agent/commit/2541398e2dc0d7232ff46fc7ce124f7fe9d160c7))
* **tray:** system tray shell around the ingest core ([#12](https://github.com/s3ntin3l8/branchdam-agent/issues/12)) ([2789fa6](https://github.com/s3ntin3l8/branchdam-agent/commit/2789fa640f8594c49c24727b85ab4bc0ff62e28c))


### Bug Fixes

* **ingest:** naming collisions and verify failure cleanup ([#23](https://github.com/s3ntin3l8/branchdam-agent/issues/23)) ([bd373bf](https://github.com/s3ntin3l8/branchdam-agent/commit/bd373bfb6803e192536ef6d23a905b9b263166d8))

## Changelog

All notable changes to this project are tracked here by
[release-please](https://github.com/googleapis/release-please), cut from
[Conventional Commits](https://www.conventionalcommits.org/).
