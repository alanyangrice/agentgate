# One image holds both programs: the gateway and the fake model server.
# Each pod says which one it runs (the "command" line in the chart).
#
# The programs are built on your machine by scripts/k8s.sh, for Linux, and
# only copied in here. A Go program built with CGO_ENABLED=0 needs nothing
# else on disk: no shell, no libraries. So the image starts from "scratch",
# which is an empty image, and is a few megabytes in all.
FROM scratch
COPY gateway fakeserver /
# Run as an ordinary user, not root. A program that is broken into can then
# do less. 65532 is the number commonly used for "nobody in particular".
USER 65532:65532
