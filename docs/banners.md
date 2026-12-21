# Server banners

Hotline 1.8 clients show a banner image at the top of the server window. Banner display is only
known to work in Hotline 1.8 clients.

Banners must be JPEG or GIF, at most 262,140 bytes, and the standard size is 468 × 60 pixels.
Images are served as provided, without conversion or image-content validation.

## A single banner

`config.yaml` names one banner file, relative to the configuration directory:

```yaml
BannerFile: "banner.gif"
```

A new configuration directory includes an animated `banner.gif` to start from.

## A random banner for each session

To choose a random banner for each client session, add `BannerDirectory`:

```yaml
BannerFile: "banner.gif"    # Single banner, and fallback for directory mode
BannerDirectory: "banners" # Optional; relative to the configuration directory
```

Create the directory and place JPEG or GIF banners inside it. Absolute directory paths are also
accepted. Banners are always read from the local filesystem, whatever file storage backend serves
the file library.

The server loads readable, nonempty `.jpg`, `.jpeg`, and `.gif` files (case-insensitively) from
the directory's immediate contents. Hidden files, subdirectories, and symlinks are skipped.

When `BannerDirectory` is set, it takes precedence over `BannerFile`. Each session gets an equally
likely choice and keeps that image for repeat downloads. Different sessions can receive the same
image, and JPEG and GIF banners can be mixed. Images are cached in memory, so the directory's size
determines the pool's memory use.

If the directory is missing, unreadable, or contains no usable images, the server logs a warning
and uses `BannerFile`. `BannerFile` can be omitted in directory mode if no fallback is wanted. If
neither source can be loaded, startup fails.

## Linking the banner to a web page

To have the banner open a web page when a user clicks it, set `BannerURL`:

```yaml
BannerURL: "https://example.com/"
```

A new configuration directory links to the Mobius home page, `https://morphing.cloud/mobius`.
Change it to your own page, or set it to `""` for no link. A configuration without the setting has
no link.

The URL must be an absolute `http` or `https` URL of at most 255 ASCII characters. Percent-encode any
others. The link applies to every banner, in both modes, and is sent only when there is a banner
to show. What a client does with it is up to the client.

## Changing banners on a running server

After adding, removing, or replacing images, send `SIGHUP` or use
[`POST /api/v1/reload`](http-api.md). A failed reload keeps the previous working images.

- New sessions use the refreshed pool. Existing directory-mode sessions keep their selected image,
  including a fallback image.
- Single-file mode uses the refreshed banner for later download requests.
- Downloads already requested always finish with the bytes and size captured for that transfer.

Restart the server after changing `BannerDirectory`, `BannerFile`, or `BannerURL` in `config.yaml`. There is no
automatic directory watching or timed rotation.
