# 打过的补丁

这是 Xray core v1.260327.0 的副本，只有两处改动，都是修数据竞争。

上游的修复在 main 分支上，但还没有进任何发布版本，所以这里用的是打过
补丁的副本。`go.mod` 里有一条 `replace` 指向这个目录。

## 1. `transport/internet/splithttp/client.go`：响应体发布时没有同步

`WaitReadCloser` 把响应体交给读的一侧时没有同步：写的一侧改字段，读的
一侧同时在读同一个字段。XHTTP 的每一条连接都会撞上，竞态检测器每次都报。

上游的修法是把字段换成 `atomic.Pointer`，读的一侧先取一次指针，为空就
等一个信号再取一次。

## 2. `transport/internet/splithttp/upload_queue.go`：上传队列的读者没有同步

`uploadQueue` 的 `reader` 字段同样是没有同步的读写：`Close` 写它、`Read`
读它。上游的修法是换成 `atomic.Pointer[httpServerConn]`，并把关闭的
标志换成 `done.Instance`。

## 怎么确认这份副本是干净的

```sh
go test -race -count=2 ./internal/transport/
```

没有 "WARNING: DATA RACE" 就是干净的。

上游修好之后，把 `go.mod` 里的 `replace` 去掉、`third_party/xray-core`
删掉，再升级依赖即可。
