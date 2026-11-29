# Gramless

A privacy-focused viewer for public Instagram profiles and posts. No account, tracking, JavaScript, or ads. Gramless proxies photos and videos so your browser only connects to the instance.

| Profile preview | Carousel preview |
| --- | --- |
| <img src="docs/images/profile.png" width="320" alt="Illustrated profile preview with a three-column post grid"> | <img src="docs/images/post.png" width="320" alt="Illustrated post preview with a carousel arrow and slide counter"> |

Enter a username or `@username` for a profile. For a post, enter `p/SHORTCODE` or paste its full Instagram link. You can download a photo or video from its post, including individual carousel items. Profiles show public Highlights and active Story links when Instagram supplies them. Some Stories are unavailable to logged-out visitors.

## Run locally

### From source

Requires Go 1.22 or newer.

```sh
go run ./cmd/server
```

For a standalone binary, run `go build -o gramless ./cmd/server`, then `./gramless`.

### Docker

```sh
docker compose up -d --build
```

Open [localhost:8080](http://localhost:8080).

[Public instances](INSTANCES.md) · [Setup and configuration](docs/setup.md)

Licensed under the [MIT License](LICENSE).
