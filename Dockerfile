FROM golang:1.27-alpine3.25 AS build

# renovate: datasource=github-releases depName=gohugoio/hugo
ENV HUGO_VERSION=v0.173.2
RUN apk update && \
    apk add --no-cache git gcc g++ musl-dev && \
    go install github.com/magefile/mage@latest

WORKDIR /hugo
RUN git clone --branch $HUGO_VERSION https://github.com/gohugoio/hugo.git . &&\
  go build -v

RUN mage hugo && mage install

WORKDIR /eagle/

COPY ./go.mod ./
COPY ./go.sum ./
RUN go mod download

COPY . /eagle/
RUN go build -o main ./cmd/eagle

FROM alpine:3.25

COPY --from=build /eagle/main /bin/eagle
COPY --from=build /hugo/hugo /bin/hugo

ENV UID=501

RUN apk update && \
  apk add --no-cache git ca-certificates openssh tor tzdata mailcap vips-tools && \
  addgroup -g $UID eagle && \
  adduser -D -h /app -u 1000 -G users eagle && \
  mkdir -p /app/source /app/public /app/data && \
  chown -R eagle /app

USER eagle

RUN git config --global user.name "Eagle" && \
  git config --global user.email "eagle@eagle" && \
  git config --global pull.rebase true

WORKDIR /app
VOLUME /app/source
VOLUME /app/public
VOLUME /app/data

EXPOSE 8080

CMD ["eagle"]
