// node --test scripts/*.test.mjs（Node 22.18+ 直接加载 .ts）。
// 样例取自各项目 README 和官方安装文档里的 docker run 命令。
import { test } from "node:test";
import assert from "node:assert/strict";
import { DockerRunError, parseDockerRun } from "../src/lib/docker-run.ts";

const reasons = (r) => r.notes.map((n) => [n.arg, n.reason]);
const noHealth = { mode: "inherit", command: "", interval: 0, timeout: 0, retries: 0, start: 0 };
const code = (text) => {
  try {
    parseDockerRun(text);
  } catch (e) {
    return e instanceof DockerRunError ? e.code : String(e);
  }
  return "ok";
};

// ---- 真实项目的命令 ----

test("vaultwarden：续行、引号、长参数，绑定 IP 和主机目录列进提示", () => {
  const r = parseDockerRun(`docker run --detach --name vaultwarden \\
  --env DOMAIN="https://vw.domain.tld" \\
  --volume /vw-data/:/data/ \\
  --restart unless-stopped \\
  --publish 127.0.0.1:8000:80 \\
  vaultwarden/server:latest`);
  assert.equal(r.kind, "run");
  assert.equal(r.image, "vaultwarden/server:latest");
  assert.equal(r.name, "vaultwarden");
  assert.deepEqual(r.env, [["DOMAIN", "https://vw.domain.tld"]]);
  assert.deepEqual(r.volumes, ["/data"]);
  assert.deepEqual(r.ports, ["8000:80"]);
  assert.equal(r.command, "");
  assert.deepEqual(r.health, noHealth);
  assert.deepEqual(reasons(r), [
    ["--volume /vw-data/:/data/", "bindMount"],
    ["--publish 127.0.0.1:8000:80", "bindIp"],
  ]);
});

test("portainer：先 docker volume create 再 docker run，docker.sock 不变成卷", () => {
  const r = parseDockerRun(`docker volume create portainer_data
docker run -d -p 8000:8000 -p 9443:9443 --name portainer --restart=always -v /var/run/docker.sock:/var/run/docker.sock -v portainer_data:/data portainer/portainer-ce:lts`);
  assert.equal(r.image, "portainer/portainer-ce:lts");
  assert.equal(r.name, "portainer");
  assert.deepEqual(r.ports, ["8000:8000", "9443:9443"]);
  assert.deepEqual(r.volumes, ["/data"]);
  assert.deepEqual(reasons(r), [
    ["-v /var/run/docker.sock:/var/run/docker.sock", "hostPath"],
    ["docker volume create portainer_data", "volumeCreate"],
  ]);
});

test("uptime-kuma：--restart=always 和命名卷，没有提示", () => {
  const r = parseDockerRun("docker run -d --restart=always -p 3001:3001 -v uptime-kuma:/app/data --name uptime-kuma louislam/uptime-kuma:1");
  assert.equal(r.image, "louislam/uptime-kuma:1");
  assert.equal(r.name, "uptime-kuma");
  assert.deepEqual(r.ports, ["3001:3001"]);
  assert.deepEqual(r.volumes, ["/app/data"]);
  assert.deepEqual(r.notes, []);
});

test("jellyfin：--mount 写法、--user、host 网络，行尾 \\ 后面跟注释的续行", () => {
  const r = parseDockerRun(`docker run -d \\
 --name jellyfin \\
 --user uid:gid \\
 --net=host \\
 --volume /path/to/config:/config \\ # Alternatively --volume jellyfin-config:/config
 --volume /path/to/cache:/cache \\ # Alternatively --volume jellyfin-cache:/cache
 --mount type=bind,source=/path/to/media,target=/media \\
 --restart=unless-stopped \\
 jellyfin/jellyfin`);
  assert.equal(r.image, "jellyfin/jellyfin");
  assert.equal(r.name, "jellyfin");
  assert.deepEqual(r.volumes, ["/config", "/cache", "/media"]);
  assert.deepEqual(r.ports, []);
  assert.deepEqual(reasons(r), [
    ["--user uid:gid", "unsupported"],
    ["--net=host", "network"],
    ["--volume /path/to/config:/config", "bindMount"],
    ["--volume /path/to/cache:/cache", "bindMount"],
    ["--mount type=bind,source=/path/to/media,target=/media", "bindMount"],
  ]);
});

test("homeassistant：--privileged、/etc/localtime、/run/dbus 只读、--network=host、-e TZ", () => {
  const r = parseDockerRun(`docker run -d \\
  --name homeassistant \\
  --privileged \\
  --restart=unless-stopped \\
  -e TZ=MY_TIME_ZONE \\
  -v /PATH_TO_YOUR_CONFIG:/config \\
  -v /run/dbus:/run/dbus:ro \\
  --network=host \\
  ghcr.io/home-assistant/home-assistant:stable`);
  assert.equal(r.image, "ghcr.io/home-assistant/home-assistant:stable");
  assert.equal(r.name, "homeassistant");
  assert.deepEqual(r.env, [["TZ", "MY_TIME_ZONE"]]);
  assert.deepEqual(r.volumes, ["/config"]);
  assert.deepEqual(reasons(r), [
    ["--privileged", "unsupported"],
    ["-v /PATH_TO_YOUR_CONFIG:/config", "bindMount"],
    ["-v /run/dbus:/run/dbus:ro", "hostPath"],
    ["--network=host", "network"],
  ]);
});

test("nginx-proxy-manager：一个参数一行，相对路径的主机目录", () => {
  const r = parseDockerRun(`docker run -d \\
  --name npm \\
  -p 80:80 -p 81:81 -p 443:443 \\
  -v ./data:/data \\
  -v ./letsencrypt:/etc/letsencrypt \\
  jc21/nginx-proxy-manager:latest`);
  assert.deepEqual(r.ports, ["80:80", "81:81", "443:443"]);
  assert.deepEqual(r.volumes, ["/data", "/etc/letsencrypt"]);
  assert.deepEqual(reasons(r), [
    ["-v ./data:/data", "bindMount"],
    ["-v ./letsencrypt:/etc/letsencrypt", "bindMount"],
  ]);
});

test("immich：给的是 docker compose 命令，引导到容器组", () => {
  const r = parseDockerRun(`wget -O docker-compose.yml https://github.com/immich-app/immich/releases/latest/download/docker-compose.yml
wget -O .env https://github.com/immich-app/immich/releases/latest/download/example.env
docker compose up -d`);
  assert.deepEqual(r, { kind: "compose", compose: "", name: "" });
  assert.deepEqual(parseDockerRun("docker compose run --rm web"), { kind: "compose", compose: "", name: "" });
  assert.deepEqual(parseDockerRun("docker-compose up -d"), { kind: "compose", compose: "", name: "" });
});

// ---- 命令前缀和变体 ----

test("sudo、docker container run、docker create、podman、nerdctl、带全局参数", () => {
  for (const cmd of [
    "sudo docker run --name a redis:7",
    "sudo -E docker run --name a redis:7",
    "docker container run --name a redis:7",
    "docker create --name a redis:7",
    "docker container create --name a redis:7",
    "podman run --name a redis:7",
    "nerdctl run --name a redis:7",
    "nerdctl -n k8s.io run --name a redis:7",
    "docker --context remote run --name a redis:7",
    "docker.exe run --name a redis:7",
    "DOCKER_HOST=tcp://x:2375 docker run --name a redis:7",
  ]) {
    const r = parseDockerRun(cmd);
    assert.deepEqual([r.image, r.name, r.notes], ["redis:7", "a", []], cmd);
  }
});

test("行首提示符：$、#、%、>、user@host:~$、[root@host ~]#、PS C:\\>", () => {
  for (const cmd of ["$ docker run redis:7", "# docker run redis:7", "% docker run redis:7", "> docker run redis:7", "pi@raspberrypi:~ $ docker run redis:7", "user@host:~$ docker run redis:7", "[root@host ~]# docker run redis:7", "PS C:\\Users\\me> docker run redis:7"]) {
    const r = parseDockerRun(cmd);
    assert.deepEqual([r.image, r.notes], ["redis:7", []], cmd);
  }
});

// ---- 换行和续行、网页复制的字符 ----

test("Windows cmd 的 ^ 续行、PowerShell 的反引号续行、\\r\\n，Windows 路径当主机目录", () => {
  const cmd = parseDockerRun("docker run -d ^\r\n  --name jellyfin ^\r\n  -p 8096:8096 ^\r\n  -v C:\\jellyfin\\config:/config ^\r\n  jellyfin/jellyfin");
  assert.deepEqual([cmd.image, cmd.name, cmd.ports, cmd.volumes], ["jellyfin/jellyfin", "jellyfin", ["8096:8096"], ["/config"]]);
  assert.deepEqual(reasons(cmd), [["-v C:/jellyfin/config:/config", "bindMount"]]);
  const ps = parseDockerRun("docker run -d `\r\n  --name jf `\n  -e TZ=Asia/Shanghai `\n  -p 8096:8096 `\n  jellyfin/jellyfin");
  assert.deepEqual([ps.image, ps.name, ps.env, ps.ports, ps.notes], ["jellyfin/jellyfin", "jf", [["TZ", "Asia/Shanghai"]], ["8096:8096"], []]);
});

test("网页复制：智能引号、长破折号、全角空格、不换行空格、零宽字符、全角冒号、反斜杠后多余的空格", () => {
  const r = parseDockerRun("docker run —name web –d\u00a0-p 8080：80\u3000-e TZ=“Asia/Shanghai” -e ‘A=b c’ \\  \n  —restart unless-stopped\u200b nginx:alpine");
  assert.equal(r.image, "nginx:alpine");
  assert.equal(r.name, "web");
  assert.deepEqual(r.ports, ["8080:80"]);
  assert.deepEqual(r.env, [["TZ", "Asia/Shanghai"], ["A", "b c"]]);
  assert.deepEqual(r.notes, []);
});

test("网页上丢了反斜杠的折行：缩进的下一行接到 docker run 上；代码块围栏去掉", () => {
  const r = parseDockerRun("```bash\ndocker run -d --name web\n    -p 8080:80\n    -v data:/data\n    nginx\n```");
  assert.deepEqual([r.image, r.name, r.ports, r.volumes, r.notes], ["nginx", "web", ["8080:80"], ["/data"], []]);
});

// ---- 多条命令和注释 ----

test("README 里的几步：注释、docker pull、&&、说明文字，只取 docker run", () => {
  const r = parseDockerRun(`Run the following command:

# Pull the image first
docker pull vaultwarden/server:latest && docker run -d --name vw -p 80:80 vaultwarden/server:latest
docker logs -f vw`);
  assert.equal(r.image, "vaultwarden/server:latest");
  assert.equal(r.name, "vw");
  assert.deepEqual(reasons(r), [
    ["docker pull vaultwarden/server:latest", "pull"],
    ["docker logs -f vw", "extra"],
  ]);
});

test("多条 docker run 只填第一条，其余列出", () => {
  const r = parseDockerRun("docker run -d --name db -e POSTGRES_PASSWORD=x postgres:16\ndocker run -d --name app -p 3000:3000 --link db ghcr.io/x/app");
  assert.deepEqual([r.image, r.name, r.ports], ["postgres:16", "db", []]);
  assert.deepEqual(reasons(r), [["docker run -d --name app -p 3000:3000 --link db ghcr.io/x/app", "otherRun"]]);
});

// ---- 参数写法 ----

test("短参数：合在一起、值连着写或跟在后面，-- 之后和镜像之后的参数属于命令", () => {
  const r = parseDockerRun("docker run -dit --rm -p8080:80 -p 53:53/UDP -e A=1 -eB=x=y -v data:/var/lib/x -m 512m --cpus=1.5 -- nginx:alpine nginx -g 'daemon off;'");
  assert.equal(r.image, "nginx:alpine");
  assert.deepEqual(r.ports, ["8080:80", "53:53/udp"]);
  assert.deepEqual(r.env, [["A", "1"], ["B", "x=y"]]);
  assert.deepEqual(r.volumes, ["/var/lib/x"]);
  assert.equal(r.memoryMb, 512);
  assert.equal(r.cpus, 1.5);
  assert.equal(r.command, "nginx -g 'daemon off;'");
  assert.deepEqual(reasons(r), [["--rm", "rm"]]);
  assert.deepEqual(parseDockerRun("docker run -dp 9000:9000 img").ports, ["9000:9000"]);
});

test("--name x 和 --name=x、--env=K=v 和 -e K=v 相同；值里的等号保留；-e KEY 不带值", () => {
  for (const cmd of ["docker run --name=web --env=K=a=b img", "docker run --name web -e K=a=b img"]) {
    const r = parseDockerRun(cmd);
    assert.deepEqual([r.name, r.env, r.notes], ["web", [["K", "a=b"]], []]);
  }
  const r = parseDockerRun("docker run -e TZ --env=EMPTY= img");
  assert.deepEqual(r.env, [["TZ", ""], ["EMPTY", ""]]);
  assert.deepEqual(reasons(r), [["-e TZ", "envHost"]]);
});

test("端口：只写容器端口、范围、绑定 IP（含 IPv6）、节点端口范围对一个容器端口、超过 100 个", () => {
  const r = parseDockerRun("docker run -p 80 -p 8080-8082:80-82 -p 0.0.0.0:81:80 -p [::1]:8443:443/tcp -p 127.0.0.1::53/udp -p 9000-9010:9000 -p 10000-20000:10000-20000/udp -p 1-2:3-5 img");
  assert.deepEqual(r.ports, ["80:80", "8080:80", "8081:81", "8082:82", "81:80", "8443:443", "53:53/udp", "9000:9000"]);
  assert.deepEqual(reasons(r), [
    ["-p 80", "sameHostPort"],
    ["-p [::1]:8443:443/tcp", "bindIp"],
    ["-p 127.0.0.1::53/udp", "sameHostPort"],
    ["-p 127.0.0.1::53/udp", "bindIp"],
    ["-p 9000-9010:9000", "hostRange"],
    ["-p 10000-20000:10000-20000/udp", "tooManyPorts"],
    ["-p 1-2:3-5", "badValue"],
  ]);
});

test("卷：命名卷、匿名卷、:ro,z 选项、--mount 的 src/dst/readonly、单个文件、--tmpfs，去重", () => {
  const r = parseDockerRun(
    "docker run -v /cache -v name:/path:ro,z -v ./conf:/etc/app:ro -v db:/var/lib/db --mount type=bind,src=/srv/x,dst=/x,readonly --mount type=volume,src=db,dst=/var/lib/db --mount type=tmpfs,target=/tmp --tmpfs /run:rw,size=64m -v ./nginx.conf:/etc/nginx/nginx.conf:ro -v /etc/localtime:/etc/localtime:ro img",
  );
  assert.deepEqual(r.volumes, ["/cache", "/path", "/etc/app", "/var/lib/db", "/x"]);
  assert.deepEqual(reasons(r), [
    ["-v name:/path:ro,z", "mountOption"],
    ["-v ./conf:/etc/app:ro", "bindMount"],
    ["-v ./conf:/etc/app:ro", "mountOption"],
    ["--mount type=bind,src=/srv/x,dst=/x,readonly", "bindMount"],
    ["--mount type=bind,src=/srv/x,dst=/x,readonly", "mountOption"],
    ["--mount type=tmpfs,target=/tmp", "tmpfs"],
    ["--tmpfs /run:rw,size=64m", "tmpfs"],
    ["-v ./nginx.conf:/etc/nginx/nginx.conf:ro", "bindFile"],
    ["-v /etc/localtime:/etc/localtime:ro", "hostPath"],
  ]);
});

test("重启策略：always 和 unless-stopped 不提示，on-failure:3 和 no 提示", () => {
  assert.deepEqual(parseDockerRun("docker run --restart=always --restart unless-stopped img").notes, []);
  assert.deepEqual(reasons(parseDockerRun("docker run --restart=on-failure:3 --restart no img")), [
    ["--restart=on-failure:3", "restart"],
    ["--restart no", "restart"],
  ]);
});

test("内存和 CPU：没有单位是字节，k、m、g、MB、GiB 换算，不足 1 MB 进成 1；写错的提示", () => {
  const mem = (v) => parseDockerRun(`docker run --memory ${v} img`).memoryMb;
  assert.deepEqual([mem("512m"), mem("1g"), mem("1.5G"), mem("268435456"), mem("100k"), mem("512MB"), mem("2GiB")], [512, 1024, 1536, 256, 1, 512, 2048]);
  assert.equal(parseDockerRun("docker run --cpus 0.5 img").cpus, 0.5);
  const bad = parseDockerRun("docker run -m lots --cpus=-1 img");
  assert.deepEqual([bad.memoryMb, bad.cpus], [0, 0]);
  assert.deepEqual(reasons(bad), [["-m lots", "badValue"], ["--cpus=-1", "badValue"]]);
});

test("健康检查：--health-cmd 是 CMD-SHELL，1m30s、500ms、1h 换成秒；--no-healthcheck 是关闭", () => {
  const r = parseDockerRun(`docker run --health-cmd "curl -f http://localhost/ || exit 1" --health-interval 1m30s --health-timeout=500ms --health-retries 5 --health-start-period 1h img`);
  assert.deepEqual(r.health, { mode: "cmd-shell", command: "curl -f http://localhost/ || exit 1", interval: 90, timeout: 1, retries: 5, start: 3600 });
  assert.equal(parseDockerRun("docker run --no-healthcheck img").health.mode, "disabled");
  assert.deepEqual(reasons(parseDockerRun("docker run --health-interval 30 img")), [["--health-interval 30", "badValue"]]);
});

test("引号：单引号原样，双引号里只转义 $ ` \" \\，引号外反斜杠转义下一个字符", () => {
  const r = parseDockerRun(`docker run -e 'A=it\\s $x' -e "B=say \\"hi\\" \\n" -e C=a\\ b img sh -c 'echo "$HOME"'`);
  assert.deepEqual(r.env, [["A", "it\\s $x"], ["B", 'say "hi" \\n'], ["C", "a b"]]);
  assert.equal(r.command, `sh -c 'echo "$HOME"'`);
  assert.deepEqual(r.notes, []);
});

test("引号外或双引号里的 $、命令替换、%VAR% 原本由 shell 展开，按原文填入并提示", () => {
  const r = parseDockerRun('docker run -e PASS=$DB_PASS -v "$PWD/conf:/etc/app" -e ID=$(id -u) -e W=%USERPROFILE% img echo $HOME');
  assert.deepEqual(r.env, [["PASS", "$DB_PASS"], ["ID", "$(id -u)"], ["W", "%USERPROFILE%"]]);
  assert.deepEqual(r.volumes, ["/etc/app"]);
  assert.deepEqual(reasons(r), [
    ["-e PASS=$DB_PASS", "shellVar"],
    ["-v $PWD/conf:/etc/app", "shellVar"],
    ["-v $PWD/conf:/etc/app", "bindMount"],
    ["-e 'ID=$(id -u)'", "shellVar"],
    ["-e W=%USERPROFILE%", "shellVar"],
    ["echo $HOME", "shellVar"],
  ]);
});

test("一个参数解析不了不影响其余：引号没配对、参数缺值、不认识的参数", () => {
  const q = parseDockerRun("docker run -e 'A=1 -p 80:80 img");
  assert.deepEqual([q.image, q.ports, q.env], ["img", ["80:80"], [["A", "1"]]]);
  assert.deepEqual(reasons(q), [["-e A=1", "quote"]]);
  const tail = parseDockerRun("docker run -p 80:80 --some-new-flag img --name");
  assert.deepEqual([tail.image, tail.ports, tail.command], ["img", ["80:80"], "--name"]);
  assert.deepEqual(reasons(tail), [["--some-new-flag", "unsupported"]]);
  const missing = parseDockerRun("docker run --name x img");
  assert.equal(missing.image, "img");
});

test("表单不支持或 Nagi 不采用的参数一个不落地列出，按原样写", () => {
  const r = parseDockerRun(
    "docker run --privileged --network host --restart=on-failure:3 --entrypoint /bin/sh -u 1000:1000 -l a=b --label-file x -w /app --cap-add NET_ADMIN --device /dev/net/tun --env-file ./.env --gpus all --network=bridge -h box --add-host h:1.2.3.4 --shm-size 1g img",
  );
  assert.equal(r.image, "img");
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
    ["--gpus all", "unsupported"],
    ["-h box", "unsupported"],
    ["--add-host h:1.2.3.4", "unsupported"],
    ["--shm-size 1g", "unsupported"],
  ]);
  const named = parseDockerRun("docker run --name My_App.1 img");
  assert.equal(named.name, "my-app-1");
  assert.deepEqual(reasons(named), [["--name My_App.1", "name"]]);
});

// ---- compose ----

test("compose 片段：完整文件原样、单个服务包进 services、只有服务内容时起名", () => {
  const full = "services:\n  web:\n    image: nginx\n    ports:\n      - \"80:80\"\n";
  assert.deepEqual(parseDockerRun(full), { kind: "compose", compose: full, name: "web" });
  assert.deepEqual(parseDockerRun("  uptime-kuma:\n    image: louislam/uptime-kuma:1\n    volumes:\n      - ./data:/app/data\n"), {
    kind: "compose",
    compose: "services:\n  uptime-kuma:\n    image: louislam/uptime-kuma:1\n    volumes:\n      - ./data:/app/data\n",
    name: "uptime-kuma",
  });
  assert.deepEqual(parseDockerRun("image: vaultwarden/server:latest\nrestart: unless-stopped\nvolumes:\n  - ./vw-data:/data"), {
    kind: "compose",
    compose: "services:\n  server:\n    image: vaultwarden/server:latest\n    restart: unless-stopped\n    volumes:\n      - ./vw-data:/data\n",
    name: "server",
  });
  // 几个服务时不填名称。
  assert.equal(parseDockerRun("services:\n  db:\n    image: postgres\n  app:\n    image: x\n").name, "");
});

test("不是 docker run 也不是 compose、没有镜像时报错", () => {
  assert.equal(code("   \n "), "empty");
  assert.equal(code("kubectl run x --image=y"), "notDockerRun");
  assert.equal(code("docker ps -a"), "notDockerRun");
  assert.equal(code("docker run -d"), "noImage");
  assert.equal(code("docker run -d --name x"), "noImage");
});
