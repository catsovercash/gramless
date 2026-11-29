<p align="center">
  <img src="docs/images/gramless.svg" width="96" height="96" alt="gramless">
</p>

# gramless

a privacy-focused viewer for public instagram profiles and posts. no account, tracking, javascript, or ads. gramless proxies photos and videos so your browser only connects to the instance.

| profile preview | carousel preview |
| --- | --- |
| <img src="docs/images/profile.png" width="320" alt="illustrated profile preview with a three-column post grid"> | <img src="docs/images/post.png" width="320" alt="illustrated post preview with a carousel arrow and slide counter"> |

enter a username or `@username` for a profile. for a post, enter `p/shortcode` or paste its full instagram link. you can download a photo or video from its post, including individual carousel items. profiles show public highlights and active story links when instagram supplies them. some stories are unavailable to logged-out visitors.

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
