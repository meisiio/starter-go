FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod main.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/stub .

FROM scratch
COPY --from=build /out/stub /stub
USER 10001:10001
ENTRYPOINT ["/stub"]
