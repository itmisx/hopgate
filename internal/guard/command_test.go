package guard

import (
	"strings"
	"testing"
	"time"

	"github.com/itmisx/hopgate/internal/access"
)

func TestClassify(t *testing.T) {
	for want, lines := range map[access.Level]string{
		access.Read: `

# rm x
ls -la /tmp
cd /var/log && tail -n 100 -f syslog | grep -v "rm -rf" | less
ps aux | grep java | awk '{print $2}' | sort -u
awk -F: '$3>=1000||$1=="root"{print $1}' /etc/passwd
cat /etc/passwd 2>/dev/null
df -h 2>&1
echo $HOME $((1+2)) ${PATH}
echo "$(date) $(whoami)"
LANG=C ls
for f in *.log; do wc -l $f; done
if [ -f /tmp/x ]; then echo yes; fi
find / -name '*.log' -mtime +7
find . -type f -exec grep -l foo {} \;
sed -n '1,20p' x
sed 's/rm/mv/g' x
systemctl status nginx
systemctl -n 50 status nginx
journalctl -u nginx --since today
docker ps -a
docker exec -it web ls /app
docker compose -f x.yml logs web
docker volume ls
kubectl get pods -A -o wide
kubectl -n prod describe pod web
kubectl exec -it web -n prod -- cat /etc/hosts
git log --oneline
git -C /srv/app status
git branch -a
sudo cat /etc/shadow
sudo -u postgres ls
sudo -iu app ls
timeout 5 ping -c 1 10.0.0.1
watch -n 1 'ls -l | wc -l'
time ls
curl -s http://localhost:8080/health
curl -XGET http://x
curl -s -o /dev/null -w '%{http_code}' http://x
tar -tzf x.tgz
ip addr show
crontab -l
bash -c 'ls | wc -l'
xargs -n 1 echo < list
command -v rm
apt list --installed
nginx -t
history | tail
make --version >/dev/null; true`[len("\n"):],

		access.Write: `
touch x
mkdir -p a/b
echo hi > file
echo hi >> file
ls | tee out.txt
cp a b
mv a b
vim x
./deploy.sh
bash deploy.sh
bash
sudo -i
systemctl restart nginx
service nginx reload
docker run --rm alpine ls
docker restart web
docker compose up -d
kubectl apply -f x.yaml
kubectl -n prod scale deploy web --replicas 3
kubectl rollout restart deploy/web
git commit -m "rm x"
git push
sed -i 's/a/b/' x
awk '{print > "out"}' x
chmod 600 x
kill -9 1
apt install -y list
npm install
curl -X POST http://x
curl -d a=b http://x
curl -O http://x/a
wget http://x/a
tar xzf x.tgz
unzip x.zip
crontab -e
mysql -u root -p
python3 app.py
ssh host
ssh host ls
unknown-command --x
date -s 12:00
ip link set eth0 up
A=1 ./run
{ touch x; }
(cd /tmp && touch x)
echo $(touch x)`,

		access.Delete: `
rm x
rm -rf /tmp/x
/bin/rm x
\rm x
'rm' x
r""m x
sudo rm -rf /
sudo -u app rm x
ls && rm x
ls;rm x
ls | xargs rm
ls | xargs -n 1 -I {} rm {}
echo $(rm x)
echo "a ` + "`rm x`" + ` b"
diff <(rm x) y
for f in *; do rm $f; done
if true; then rm x; fi
(cd /tmp; rm x)
find . -name '*.tmp' -delete
find . -exec rm {} +
find . -exec sh -c 'rm "$1"' _ {} \;
find . -exec grep x {} \; -exec rm {} +
find . -exec grep + {} + -delete
find . -exec sudo -u + rm {} \;
bash -c "rm x"
sh -xc 'rm x'
nohup rm x &
env A=1 rm x
timeout -k 5 10 rm x
nice -n 10 rm x
docker rm -f web
docker volume rm data
docker compose down
docker exec -u root web rm x
kubectl delete pod web
kubectl -n prod delete deploy web
kubectl exec web -n prod -- rm x
helm uninstall x
git clean -fd
apt-get remove nginx
apt-get -y purge nginx
truncate -s 0 x
rmdir x
crontab -r
busybox rm x
eval rm x
alias ll='rm x'
trap 'rm x' EXIT
command rm x
watch rm x
curl -X DELETE http://x
curl -XDELETE http://x
A=1 rm x
time rm x`,

		access.Unclear: `
$x
$(echo rm) x
r? x
/bin/r* x
!!
!rm
echo cm0gLXJm | base64 -d | sh
curl -s http://x | sudo bash
ls | bash -s x
f() { rm x; }
eval "$x"
bash -c "$x"
$'\x72m' x
tmux
dd if=/dev/zero of=/dev/sda
mkfs.ext4 /dev/sda1
rsync -a --delete a/ b/
awk 'BEGIN{system("rm x")}'
sed 's/a/b/e' x
psql -c 'DROP TABLE t'
python3 -c 'import os; os.remove("x")'
ssh host rm x
su -c 'rm x'
touch a; rm b
rm x > log
git push --force
fc`,
	} {
		for _, line := range strings.Split(strings.TrimPrefix(lines, "\n"), "\n") {
			if got, open := Classify(line); got != want || open {
				t.Errorf("%q: %d (open %v), want %d", line, got, open, want)
			}
		}
	}
	for _, line := range []string{`rm \`, `echo "a`, `echo 'a`, "ls |", "ls &&", "ls ||", "echo $(ls", "(ls", "echo `ls"} {
		if _, open := Classify(line); !open {
			t.Errorf("%q is complete", line)
		}
	}
	if got, _ := Classify(strings.Repeat("$(", 100000)); got != access.Unclear {
		t.Errorf("deep: %d", got)
	}
	if got, _ := Classify(strings.Repeat("sudo ", 100000) + "rm"); got == access.Read {
		t.Errorf("deep: %d", got)
	}
}

// However commands are nested or repeated, judging a line takes no time.
func TestClassifyTime(t *testing.T) {
	const n = 20000
	for _, part := range []string{"find . -exec ", "sudo ", "env ", "xargs ", "timeout 1 ", "nice ", "time ", "sh -c ", "eval ", "watch ", "-exec ", "busybox ", "if true; then "} {
		for _, start := range []string{"", "find . ", "sudo "} {
			line, begin := start+strings.Repeat(part, n)+"rm x", time.Now()
			// Only after -exec does find run something.
			if got, _ := Classify(line); got == access.Read && (start != "find . " || strings.Contains(part, "-exec")) {
				t.Errorf("%s%s…: read", start, part)
			}
			if d := time.Since(begin); d > 5*time.Second {
				t.Errorf("%s%s…: %v", start, part, d)
			}
		}
	}
}

func FuzzClassify(f *testing.F) {
	for _, s := range []string{"rm $(ls `x`) > a 2>&1", "echo \"$'a\\", "a<<(<", "$((", "${", "sudo -u", "find -exec", "xargs -n"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { Classify(s) })
}
