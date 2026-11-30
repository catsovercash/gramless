<p align="center">
  <img src="docs/images/gramless.svg" width="96" height="96" alt="gramless">
</p>

# gramless

a privacy-focused viewer for public instagram profiles and posts. no account, tracking, javascript, or ads. gramless proxies photos and videos so your browser only connects to the instance.

| profile preview                                                                                                                                     | carousel preview                                                                                                         |
| --------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------ |
| <img src="docs/images/profile.png" width="360" alt="Gramless profile with highlight paging arrows and video and carousel icons on post thumbnails"> | <img src="docs/images/post.png" width="360" alt="Gramless carousel with a back arrow, slide counter, and download icon"> |

enter a username or `@username` for a profile. for a post, enter `p/shortcode` or paste its full instagram link. paste an instagram highlight link to open it directly, or browse available highlights from a profile. use the download icon to save individual photos or videos from posts and highlights. active stories are unavailable in gramless.

## run locally

### from source

requires go 1.22 or newer.

```sh
go run ./cmd/server
```

for a standalone binary, run `go build -o gramless ./cmd/server`, then `./gramless`.

### docker

```sh
docker compose up -d --build
```

open [localhost:8080](http://localhost:8080).

[public instances](INSTANCES.md) · [setup and configuration](docs/setup.md)

licensed under the [mit license](LICENSE).
