// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
import { test } from "node:test";
import assert from "node:assert/strict";
import { DockerRunError, parseDockerRun } from "../src/lib/docker-run.ts";

const reasons = (r) => r.notes.map((n) => [n.arg, n.reason]);

test("vaultwarden 的例子：续行、引号、长参数，绑定 IP 和主机目录列进提示", () => {
  const r = parseDockerRun(`docker run --detach --name vaultwarden \\
  --env DOMAIN="https://vw.domain.tld" \\
  --volume /vw-data/:/data/ \\
  --restart unless-stopped \\
  --publish 127.0.0.1:8000:80 \\
  vaultwarden/server:latest`);
  assert.equal(r.image, "vaultwarden/server:latest");
  assert.equal(r.name, "vaultwarden");
  assert.deepEqual(r.env, [["DOMAIN", "https://vw.domain.tld"]]);
  assert.deepEqual(r.volumes, ["/data"]);
  assert.deepEqual(r.ports, ["8000:80"]);
  assert.equal(r.command, "");
  assert.deepEqual(reasons(r), [
    ["--volume /vw-data/:/data/", "bindMount"],
    ["--publish 127.0.0.1:8000:80", "bindIp"],
  ]);
});

test("短参数：合在一起、值连着写或跟在后面，-- 之后和镜像之后的参数属于命令", () => {
  const r = parseDockerRun("sudo docker run -dit --rm -p8080:80 -p 53:53/UDP -e A=1 -eB=x=y -v data:/var/lib/x -m 512m --cpus=1.5 -- nginx:alpine nginx -g 'daemon off;'");
  assert.equal(r.image, "nginx:alpine");
  assert.deepEqual(r.ports, ["8080:80", "53:53/udp"]);
  assert.deepEqual(r.env, [["A", "1"], ["B", "x=y"]]);
  assert.deepEqual(r.volumes, ["/var/lib/x"]);
  assert.equal(r.memoryMb, 512);
  assert.equal(r.cpus, 1.5);
  assert.equal(r.command, "nginx -g 'daemon off;'");
  assert.deepEqual(reasons(r), [["--rm", "rm"]]);
  // 带值的短参数在一组的最后：-dp 后面是 -p 的值。
  assert.deepEqual(parseDockerRun("docker run -dp 9000:9000 img").ports, ["9000:9000"]);
});

test("--name x 和 --name=x 两种写法相同；值里的等号保留", () => {
  for (const cmd of ["docker run --name=web --env=K=a=b img", "docker run --name web --env K=a=b img"]) {
    const r = parseDockerRun(cmd);
    assert.equal(r.name, "web");
    assert.deepEqual(r.env, [["K", "a=b"]]);
  }
});

test("引号：单引号原样，双引号里只转义 $ ` \" \\，引号外反斜杠转义下一个字符", () => {
  const r = parseDockerRun(`docker run -e 'A=it\\s $x' -e "B=say \\"hi\\" \\n" -e C=a\\ b img sh -c 'echo "$HOME"'`);
  assert.deepEqual(r.env, [["A", "it\\s $x"], ["B", 'say "hi" \\n'], ["C", "a b"]]);
  assert.equal(r.command, `sh -c 'echo "$HOME"'`);
  // 单引号里的 $ 不是 shell 变量，不提示。
  assert.deepEqual(reasons(r), []);
  assert.throws(() => parseDockerRun("docker run -e 'A=1 img"), (e) => e instanceof DockerRunError && e.code === "quote");
});

test("引号外或双引号里的 $ 原本由 shell 展开，填入原文并提示", () => {
  const r = parseDockerRun('docker run -e PASS=$DB_PASS -v "$PWD/conf:/etc/app" img echo $HOME');
  assert.deepEqual(r.env, [["PASS", "$DB_PASS"]]);
  assert.deepEqual(reasons(r), [
    ["-e PASS=$DB_PASS", "shellVar"],
    ["-v $PWD/conf:/etc/app", "shellVar"],
    ["-v $PWD/conf:/etc/app", "bindMount"],
    ["echo $HOME", "shellVar"],
  ]);
});

test("端口：绑定 IP（含 IPv6）、只写容器端口、范围、0.0.0.0", () => {
  const r = parseDockerRun("docker run -p 0.0.0.0:81:80 -p [::1]:8443:443/tcp -p 3000 -p 7000-7010:7000-7010 -p 127.0.0.1::53/udp img");
  assert.deepEqual(r.ports, ["81:80", "8443:443"]);
  assert.deepEqual(reasons(r), [
    ["-p [::1]:8443:443/tcp", "bindIp"],
    ["-p 3000", "noHostPort"],
    ["-p 7000-7010:7000-7010", "portRange"],
    ["-p 127.0.0.1::53/udp", "noHostPort"],
  ]);
});

test("卷：命名卷、匿名卷、主机目录、只读选项和 --mount 都取容器内路径，去重", () => {
  const r = parseDockerRun(
    "docker run -v /cache -v ./conf:/etc/app:ro -v db:/var/lib/db --mount type=bind,source=/srv/x,target=/x,readonly --mount type=volume,src=db,dst=/var/lib/db --mount type=tmpfs,target=/tmp img",
  );
  assert.deepEqual(r.volumes, ["/cache", "/etc/app", "/var/lib/db", "/x"]);
  assert.deepEqual(reasons(r), [
    ["-v ./conf:/etc/app:ro", "bindMount"],
    ["-v ./conf:/etc/app:ro", "mountOption"],
    ["--mount type=bind,source=/srv/x,target=/x,readonly", "bindMount"],
    ["--mount type=bind,source=/srv/x,target=/x,readonly", "mountOption"],
    ["--mount type=tmpfs,target=/tmp", "unsupported"],
  ]);
});

test("健康检查：--health-cmd 是 CMD-SHELL，时长换成秒；--no-healthcheck 是关闭", () => {
  const r = parseDockerRun(`docker run --health-cmd "curl -f http://localhost/ || exit 1" --health-interval 1m30s --health-timeout=500ms --health-retries 5 --health-start-period 10s img`);
  assert.deepEqual(r.health, { mode: "cmd-shell", command: "curl -f http://localhost/ || exit 1", interval: 90, timeout: 1, retries: 5, start: 10 });
  assert.equal(parseDockerRun("docker run --no-healthcheck img").health.mode, "disabled");
  assert.deepEqual(reasons(parseDockerRun("docker run --health-interval 30 img")), [["--health-interval 30", "badValue"]]);
});

test("内存单位：没有单位是字节，k、g 换算，不足 1 MB 进成 1", () => {
  assert.equal(parseDockerRun("docker run -m 1g img").memoryMb, 1024);
  assert.equal(parseDockerRun("docker run --memory=1.5G img").memoryMb, 1536);
  assert.equal(parseDockerRun("docker run --memory 268435456 img").memoryMb, 256);
  assert.equal(parseDockerRun("docker run -m 100k img").memoryMb, 1);
});

test("表单不支持或 Nagi 不采用的参数一个不落地列出，按原样写", () => {
  const r = parseDockerRun(
    "docker run --privileged --network host --restart=on-failure:3 --entrypoint /bin/sh -u 1000:1000 -l a=b --label-file x -w /app --cap-add NET_ADMIN --device /dev/net/tun --env-file ./.env -e TZ --gpus all --network=bridge --restart always -h box img",
  );
  assert.equal(r.image, "img");
  assert.deepEqual(r.env, [["TZ", ""]]);
  assert.deepEqual(reasons(r), [
    ["--privileged", "unsupported"],
    ["--network host", "network"],
    ["--restart=on-failure:3", "restart"],
    ["--entrypoint /bin/sh", "unsupported"],
    ["-u 1000:1000", "unsupported"],
    ["-l a=b", "unsupported"],
    ["--label-file x", "unsupported"],
    ["-w /app", "workdir"],
    ["--cap-add NET_ADMIN", "unsupported"],
    ["--device /dev/net/tun", "unsupported"],
    ["--env-file ./.env", "envFile"],
    ["-e TZ", "envHost"],
    ["--gpus all", "unsupported"],
    ["-h box", "unsupported"],
  ]);
  // Docker 允许的名称（大写、_ 和 .）改写成容器名的写法，并提示。
  const named = parseDockerRun("docker run --name My_App.1 img");
  assert.equal(named.name, "my-app-1");
  assert.deepEqual(reasons(named), [["--name My_App.1", "name"]]);
  // 没有填进表单的字段：-w 不当成工作目录（那会把 data/ 挂过去盖住镜像里的文件）。
  assert.equal(r.command, "");
});

test("开头的提示符、podman、docker container run、Windows 换行、注释和后面的命令", () => {
  const r = parseDockerRun("$ podman container run -d \\\r\n  --name a \\\r\n  redis:7 # cache\n docker ps");
  assert.equal(r.image, "redis:7");
  assert.equal(r.name, "a");
  assert.deepEqual(reasons(r), [["docker ps", "extra"]]);
  assert.equal(parseDockerRun("docker run img && docker logs -f x").notes[0].arg, "docker logs -f x");
});

test("不是 docker run、没有镜像、参数缺值时报错", () => {
  const code = (text) => {
    try {
      parseDockerRun(text);
    } catch (e) {
      return e instanceof DockerRunError ? e.code : String(e);
    }
    return "ok";
  };
  assert.equal(code("   \n "), "empty");
  assert.equal(code("docker compose up -d"), "notDockerRun");
  assert.equal(code("kubectl run x --image=y"), "notDockerRun");
  assert.equal(code("docker run -d --name"), "missingValue");
  assert.equal(code("docker run -d"), "noImage");
  assert.equal(code("docker run -d --name x"), "noImage");
});
