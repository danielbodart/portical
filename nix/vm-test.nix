# A router running miniupnpd, a host running Portical on its systemd source,
# and a client on the far side of the router to prove a forward carries
# traffic. Laid out as nixpkgs' own upnp test is, with IPv6 added for pinholes,
# and a second host running Portical on its Docker source, for what only a real
# Docker can show: a macvlan container has to ask for its pinhole itself.
#
# Portical's interval is set to an hour, so every change after the first pass
# has to arrive as a systemd event: a unit stopping, and a daemon-reload.
{ pkgs, self }:

let
  routerInternal = "192.168.3.1";
  routerExternal = "80.100.100.1";
  hostAddress = "192.168.3.2";
  clientAddress = "80.100.100.2";
  root = "http://${routerInternal}:5000/rootDesc.xml";

  hostIPv6 = "2001:db8:b::2";
  containerIPv6 = "2001:db8:b::40";

  ip = address: prefixLength: { inherit address prefixLength; };
  # The LAN's router, by its link-local address as a router advertisement gives
  # it. The metric beats the default route QEMU gives eth0.
  viaRouter = {
    address = "fe80::1";
    interface = "eth1";
    metric = 100;
  };

  portical = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
  porticalImage = pkgs.dockerTools.buildImage {
    name = "portical";
    tag = "test";
    config.Entrypoint = [ (pkgs.lib.getExe portical) ];
  };
  webImage = pkgs.dockerTools.buildImage {
    name = "web";
    tag = "test";
    config.Cmd = [
      "${pkgs.busybox}/bin/httpd"
      "-f"
      "-p"
      "8082"
      "-h"
      "${pkgs.writeTextDir "index.html" "from a container"}"
    ];
  };

  listen =
    port:
    "${pkgs.python3}/bin/python3 -m http.server --bind :: --directory ${pkgs.writeTextDir "index.html" "port ${toString port}"} ${toString port}";
in
pkgs.testers.runNixOSTest {
  name = "portical";

  nodes = {
    router = {
      virtualisation.vlans = [
        1
        2
      ];
      networking.nat = {
        enable = true;
        internalInterfaces = [ "eth2" ];
        externalInterface = "eth1";
      };
      # miniupnpd's iptables backend cannot find iptables in the VM.
      networking.nftables.enable = true;
      networking.firewall.trustedInterfaces = [ "eth2" ];
      boot.kernel.sysctl."net.ipv6.conf.all.forwarding" = 1;
      # The module makes the chain miniupnpd puts pinholes in, and nothing
      # jumps to it. This is the firewall they are holes in.
      networking.nftables.tables.miniupnpd.content = ''
        chain forward {
          type filter hook forward priority filter; policy drop;
          ct state established,related accept
          ct status dnat accept
          iifname "eth2" accept
          jump miniupnpd
        }
      '';
      networking.interfaces.eth1.ipv6.addresses = [ (ip "2001:db8:a::1" 64) ];
      networking.interfaces.eth2.ipv6.addresses = [
        (ip "2001:db8:b::1" 64)
        (ip "fe80::1" 64)
      ];
      networking.interfaces.eth1.ipv4.addresses = [
        {
          address = routerExternal;
          prefixLength = 24;
        }
      ];
      networking.interfaces.eth2.ipv4.addresses = [
        {
          address = routerInternal;
          prefixLength = 24;
        }
      ];
      services.miniupnpd = {
        enable = true;
        externalInterface = "eth1";
        internalIPs = [ "eth2" ];
        appendConfig = ''
          ext_ip=${routerExternal}
          http_port=5000
          secure_mode=yes
        '';
      };
    };

    host = {
      imports = [ self.nixosModules.default ];
      virtualisation.vlans = [ 2 ];
      networking.defaultGateway = routerInternal;
      networking.defaultGateway6 = viaRouter;
      networking.interfaces.eth1.ipv6.addresses = [ (ip hostIPv6 64) ];
      networking.interfaces.eth1.ipv4.addresses = [
        {
          address = hostAddress;
          prefixLength = 24;
        }
      ];
      environment.systemPackages = [ pkgs.miniupnpc ];

      services.portical = {
        enable = true;
        inherit root;
        interval = 3600;
        openFirewall = true;
      };

      # Forwarded by an explicit term, and its port opened by openFirewall.
      systemd.services.explicit = {
        wantedBy = [ "multi-user.target" ];
        serviceConfig.ExecStart = listen 8080;
        portical.forward = [ "8080/tcp" ];
        portical.pinhole = [ "8080/tcp" ];
      };

      # Forwarded for whatever it listens on.
      systemd.services.listener = {
        wantedBy = [ "multi-user.target" ];
        serviceConfig.ExecStart = listen 9090;
        portical.forward = [ "published" ];
        portical.pinhole = [ "published" ];
      };
      networking.firewall.allowedTCPPorts = [ 9090 ];
    };

    containers = {
      imports = [ self.nixosModules.default ];
      virtualisation.vlans = [ 2 ];
      virtualisation.diskSize = 4096;
      virtualisation.docker.enable = true;
      networking.defaultGateway = routerInternal;
      networking.defaultGateway6 = viaRouter;
      networking.interfaces.eth1.ipv4.addresses = [
        {
          address = "192.168.3.3";
          prefixLength = 24;
        }
      ];
      networking.interfaces.eth1.ipv6.addresses = [ (ip "2001:db8:b::3" 64) ];
      networking.firewall.allowedTCPPorts = [ 8081 ];
      services.portical = {
        enable = true;
        inherit root;
        sources = [ "docker" ];
        interval = 3600;
        extraArgs = [
          "--helper-image"
          "portical:test"
        ];
      };
    };

    client = {
      virtualisation.vlans = [ 1 ];
      networking.interfaces.eth1.ipv6.addresses = [ (ip "2001:db8:a::2" 64) ];
      networking.interfaces.eth1.ipv6.routes = [
        {
          address = "2001:db8:b::";
          prefixLength = 64;
          via = "2001:db8:a::1";
        }
      ];
      networking.interfaces.eth1.ipv4.addresses = [
        {
          address = clientAddress;
          prefixLength = 24;
        }
      ];
    };
  };

  testScript = ''
    def mappings():
        return host.succeed("upnpc -u ${root} -l")

    def wait_for_mapping(port, present=True):
        def check(_):
            listed = mappings()
            found = any(
                f"{port}->${hostAddress}:{port}" in line and "portical:" in line
                for line in listed.splitlines()
            )
            return found == present
        retry(check, timeout_seconds=60)

    def reach(address, port):
        return client.execute(f"curl -g -sf -m 3 http://[{address}]:{port}/")[0] == 0

    def wait_for_pinhole(address, port, present=True):
        retry(lambda _: reach(address, port) == present, timeout_seconds=60)

    start_all()
    router.wait_for_unit("miniupnpd.service")
    router.wait_for_open_port(5000, "${routerInternal}")

    host.wait_for_unit("multi-user.target")
    host.succeed("systemctl cat explicit.service | grep -x 'X-Portical-Forward=8080/tcp'")

    # `published` only sees a port once the unit is listening, and a
    # listener that opens late is caught by the interval rather than an
    # event - an hour here. So the first pass is made to come after it.
    host.wait_for_open_port(8080)
    host.wait_for_open_port(9090)
    # Subscribed only once the first pass is done: a unit that stops before
    # then is not seen until the next interval. The unit is Type=notify and
    # Portical says READY=1 only then, so the restart itself returns once it
    # is watching - and fails if it never gets there.
    host.succeed("systemctl restart portical.service")

    with subtest("forwards an explicit term and a published port"):
        wait_for_mapping(8080)
        wait_for_mapping(9090)
        print(mappings())

    with subtest("the forward carries traffic from outside"):
        client.wait_until_succeeds("curl -sf http://${routerExternal}:8080/ | grep 'port 8080'")
        client.wait_until_succeeds("curl -sf http://${routerExternal}:9090/ | grep 'port 9090'")

    with subtest("a pinhole carries traffic from outside, over IPv6"):
        wait_for_pinhole("${hostIPv6}", 8080)
        wait_for_pinhole("${hostIPv6}", 9090)
        host.succeed("journalctl -u portical.service | grep 'Opened pinhole 8080/tcp for explicit.service on ${hostIPv6}'")

    with subtest("pinholes a firewall reload flushed are opened again"):
        router.succeed("nft flush chain inet miniupnpd miniupnpd")
        assert not reach("${hostIPv6}", 8080), "still open after a flush"
        host.succeed("systemctl restart portical.service")
        wait_for_pinhole("${hostIPv6}", 8080)
        wait_for_pinhole("${hostIPv6}", 9090)

    with subtest("a unit stopping removes its forward and pinhole, by event"):
        host.systemctl("stop explicit.service")
        host.wait_until_succeeds("journalctl -u portical.service | grep 'Closed pinhole 8080/tcp'")
        wait_for_mapping(8080, present=False)
        host.wait_until_succeeds("journalctl -u portical.service | grep 'Unit explicit.service inactive'")

    with subtest("a drop-in resetting the key removes its forward, on daemon-reload"):
        # One command: a pass between writing the drop-in and the reload
        # would rightly warn that the unit's files are newer than systemd's.
        host.succeed(
            "mkdir -p /run/systemd/system/listener.service.d"
            " && printf '[Unit]\\nX-Portical-Forward=\\n' > /run/systemd/system/listener.service.d/off.conf"
            " && systemctl daemon-reload"
        )
        wait_for_mapping(9090, present=False)
        assert reach("${hostIPv6}", 9090), "resetting the forwards closed a pinhole"

    with subtest("runs unprivileged, and says nothing went wrong"):
        host.succeed("test $(stat -c %u /proc/$(systemctl show -p MainPID --value portical.service)) -ne 0")
        # The STATUS= Portical leaves after each pass, beside the unit.
        host.succeed("systemctl show -p StatusText --value portical.service | grep -Ex '[0-9]+ forwards?, 1 pinhole'")
        journal = host.succeed(
            "journalctl -u portical.service "
            "_SYSTEMD_INVOCATION_ID=$(systemctl show -p InvocationID --value portical.service)"
        )
        print(journal)
        assert "Error:" not in journal, "Portical logged an error"
        assert "Warning:" not in journal, "Portical logged a warning"
        assert "FAILED" not in journal, "Portical logged a failure"

    # As a router whose firewall reload restarts miniupnpd has it. An hour
    # between passes, so a unit starting has to ask for the next one. After the
    # journal was checked, since a pass while miniupnpd is down rightly fails.
    with subtest("pinholes a restart of miniupnpd lost are opened again at the next pass"):
        router.succeed("systemctl stop miniupnpd.service")
        router.succeed("nft flush chain inet miniupnpd miniupnpd")
        assert not reach("${hostIPv6}", 9090), "still open after a flush"
        router.succeed("systemctl start miniupnpd.service")
        router.wait_for_open_port(5000, "${routerInternal}")
        host.succeed("systemctl start explicit.service")
        wait_for_pinhole("${hostIPv6}", 9090)
        host.succeed("journalctl -u portical.service | grep 'The gateway has restarted'")

    containers.wait_for_unit("docker.service")
    containers.wait_for_unit("portical.service")
    containers.succeed("docker load < ${porticalImage}", "docker load < ${webImage}")
    containers.succeed(
        "docker network create -d macvlan -o parent=eth1 --ipv6"
        " --subnet 192.168.3.0/24 --gateway ${routerInternal}"
        " --subnet 2001:db8:b::/64 --gateway 2001:db8:b::1 lan"
    )

    with subtest("a bridge container's published port gets a pinhole on the host, by event"):
        containers.succeed("docker run -d --name web -p 8081:8082 --label portical.upnp.pinhole=published web:test")
        wait_for_pinhole("2001:db8:b::3", 8081)
        containers.succeed("docker rm -f web")
        containers.wait_until_succeeds("journalctl -u portical.service | grep 'Closed pinhole 8081/tcp'")

    run = "docker run -d --name own --network lan --ip 192.168.3.40 --ip6 ${containerIPv6}"

    with subtest("a macvlan container gets a pinhole of its own, by event"):
        containers.succeed(f"{run} --label portical.upnp.pinhole=8082/tcp web:test")
        wait_for_pinhole("${containerIPv6}", 8082)

    with subtest("made again without the label, its pinhole is closed"):
        containers.succeed("docker rm -f own")
        containers.wait_until_succeeds("journalctl -u portical.service | grep 'Could not close pinhole 8082/tcp.*own is not running'")
        containers.succeed(f"{run} web:test")
        containers.wait_until_succeeds("docker exec own ${pkgs.busybox}/bin/ping -6 -c1 -W1 2001:db8:b::1")
        assert reach("${containerIPv6}", 8082), "expected the lease to outlive the container"
        # Tried again 15 seconds after it failed, by the next pass. With an hour
        # between those, something has to keep asking for one.
        containers.succeed("docker run -d --name nudge --label portical.upnp.pinhole= web:test")
        containers.wait_until_succeeds(
            "docker restart -t 0 nudge && journalctl -u portical.service | grep 'Closed pinhole 8082/tcp'", timeout=90
        )
        assert not reach("${containerIPv6}", 8082), "still open after it was closed"
        print(containers.succeed("journalctl -u portical.service; docker ps -a"))
  '';
}
