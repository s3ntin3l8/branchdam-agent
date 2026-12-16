# Third-party notices

branchDAM Agent is licensed under AGPL-3.0-or-later (see [`LICENSE`](LICENSE)).
The macOS app and the Windows installer also ship the software below.

## ExifTool

| | |
|---|---|
| Name | ExifTool |
| Author | Phil Harvey |
| Version | 13.68 |
| Homepage | https://exiftool.org |
| Licence | Artistic License (the Perl 5 version, 1.0), chosen from ExifTool's "same terms as Perl itself" (Artistic License or GNU GPL version 1 or later) |
| Standard Version of this release | https://sourceforge.net/projects/exiftool/files/Image-ExifTool-13.68.tar.gz/download (Perl distribution, used on macOS) and https://sourceforge.net/projects/exiftool/files/exiftool-13.68_64.zip/download (64-bit Windows executable) |

Copyright 2003-2026, Phil Harvey. This is free software; you can redistribute
it and/or modify it under the same terms as Perl itself (either the Perl
Artistic License or GPL).

ExifTool runs as a separate program: branchDAM Agent starts it as a child
process and does not link it. The two are shipped together as an aggregation,
and neither licence applies to the other program. ExifTool is shipped
unmodified, except that the Windows executable is renamed from
`exiftool(-k).exe` to `exiftool.exe`, so that it does not wait for a key press
when it exits.

The full licence texts are in [`third_party/exiftool/LICENSE`](third_party/exiftool/LICENSE),
which is installed next to ExifTool (`Contents/Resources/exiftool/` in the
macOS app, `exiftool\<version>\` in the Windows install directory).

### Perl runtime bundled with the Windows build

The Windows executable bundles a Perl runtime and modules in `exiftool_files\`.
They ship unchanged, with the licence and readme files they came with:

- `exiftool_files\LICENSE`
- `exiftool_files\readme_windows.txt`
- `exiftool_files\windows_exiftool.txt`
- `exiftool_files\Licenses_Strawberry_Perl.zip` (the licences of the Strawberry Perl components)
- `exiftool_files\lib\Image\ExifTool\README`

The upstream `README.txt` is installed beside `exiftool.exe`; on macOS the
upstream `README` is installed beside the `exiftool` script, and
`lib/Image/ExifTool/README` ships under `Contents/Resources/exiftool/`.

### Not affiliated

branchDAM Agent is not affiliated with or endorsed by ExifTool's author.
