# shelf

## About

shelf is a lightweight, read-only comic and manga server for Mihon and
Suwayomi, used through their Komga extension.

It's for files that no longer belong to a source: a finished series moved
out of your downloads, a series whose source has shut down, or a collection
you built yourself. Keep them in your own folders, in the layout you already
use. shelf reads titles, authors, chapter numbers and covers from the files,
and it never changes them.

shelf is deliberately small: no database, no web interface, and little
memory or CPU. It only browses, shows metadata and covers, and reads.
Reading progress stays in Mihon and Suwayomi (see
[Not supported](#not-supported)).

## Setup

1. Take one of the examples and set the library path and `SHELF_CATEGORIES`
   (see [Library](#library)):
   - [examples/compose.yaml](examples/compose.yaml): Docker Compose
   - [examples/shelf.container](examples/shelf.container): Podman Quadlet
2. Start it. The first start creates a login (see [Login](#login)).
3. In Mihon or Suwayomi, install the Komga extension and set:
   - **Address**: `http://<host>:25600`
   - **Username**, **Password**: from the login file
   - **Chapter title format**: `{title}`. The default adds the number and
     file size to every chapter name.

Container image: `ghcr.io/itsglassplus1/shelf` (amd64 and arm64). Use
`:latest` for the newest release, or `:1` to stay on a release line.
`:preview` is the newest development version.

## Configuration

| Variable | Default | |
|---|---|---|
| `SHELF_CATEGORIES` | (required) | Category folders in the library, separated by `:`, e.g. `comics/marvel:manga`. Each is a library in the extension. |
| `SHELF_IGNORE_CHAPTER_METADATA` | (none) | Categories whose files have unreliable metadata, separated by `:`. See [Bad metadata](#bad-metadata). |
| `SHELF_CACHE_MAX_MB` | `2048` | Disk space for unpacking some RAR chapters (solid archives). A solid RAR chapter larger than this can't be read. |
| `SHELF_LISTEN` | `:25600` | Listen address. |
| `SHELF_AUTH` | `on` | `off` serves without a login. Only use it when nothing else can reach shelf. |

## Login

The login is in the `credentials` file in the folder mounted at `/data`:
user `admin` and a random password. Edit the file to change them, or delete
it to get a new random password.

shelf uses plain HTTP. Outside your home network, put it behind a reverse
proxy with HTTPS.

## Library

The library is the folder mounted at `/library`. Inside it, a *category* is
a folder that holds series folders. Each category you list in
`SHELF_CATEGORIES` becomes a library in the extension:

```
/path/to/library
├── comics
│   ├── marvel                  category "comics/marvel"
│   │   ├── Daredevil (2019)
│   │   │   ├── cover.jpg
│   │   │   ├── Daredevil 001.cbz
│   │   │   └── Daredevil 002.cbz
│   │   └── Ms. Marvel (2014)
│   └── dc                      category "comics/dc"
│       └── Batman (2016)
├── manga                       category "manga"
│   ├── Berserk
│   │   ├── Vol.01 Ch.001.cbz
│   │   └── Vol.01 Ch.002/      a folder of images is a chapter too
│   ├── Frieren                 moved here from Suwayomi's downloads
│   └── _oneshots               see Oneshots below
└── scans                       not listed: ignored
```

```
SHELF_CATEGORIES: "comics/marvel:comics/dc:manga"
```

- **List the folder that directly holds the series.** Listing `comics` above
  would show `marvel` and `dc` as series. You can't list both `comics` and
  `comics/marvel`.
- **Series names must be unique across all categories.** If two folders
  share a name, shelf shows only one and says so in its log.
- Series downloaded with Mihon or Suwayomi can be moved over as they are,
  metadata included.
- Each archive or folder of images in a series is a chapter. Formats:
  `.cbz`/`.zip`, `.cbr`/`.rar`, `.cbt`/`.tar`, `.epub`, and folders of
  images.
- New and changed files show up within seconds.
- If a drive is unplugged while shelf runs, shelf keeps showing the library
  as it was, so Mihon doesn't think everything was deleted.
- In a Quadlet file, quote a setting with spaces in it:
  `Environment="SHELF_CATEGORIES=manga:light novels"`.

### Oneshots

To skip making a folder for a single-chapter story, put it in a folder
named `_oneshots` inside the category. Each file (or folder of images) in
it shows up as its own series, named after the file.

## Metadata and covers

shelf takes titles, authors, descriptions and chapter numbers from the
`ComicInfo.xml` inside the chapters (as Mihon and Suwayomi write them) or
from EPUB metadata. Without those, it uses the file and folder names.

Covers come from a `cover.jpg` (or `.png`, etc.) in the series folder, or
else the first page.

To change a series' metadata or cover, put a `ComicInfo.xml` or `cover.jpg`
in its folder. shelf also keeps copies of them in `series/<name>/` in the
data folder; you can edit or replace those instead, or delete them to have
them made again.

The first start can take a while for a large library, especially with many
`.cbr` files on a hard disk. Until it's done, opening a large series may
time out.

### Bad metadata

Some hand-collected files have wrong metadata inside them while their file
names are right. List their categories in `SHELF_IGNORE_CHAPTER_METADATA`,
for example `comics`, and shelf goes by the file names instead. Listing a
folder covers the categories inside it. A `ComicInfo.xml` in a series
folder is still used.

## Not supported

- Reading progress: the extension's Unread, In progress and Read filters do
  nothing, and Mihon's Komga tracker can't sync.
- Collections, read lists, book search.
- 7z/cb7 archives, compressed tars.
- Editing metadata or uploading through the extension.

## License

shelf is licensed under the [Apache License 2.0](LICENSE). Its chapter number
recognition is ported from [Mihon](https://github.com/mihonapp/mihon); see
[NOTICE](NOTICE) for that and for the libraries built into the binary.
