KMOD=	mac_angelcloud
SRCS=	mac_angelcloud.c

.if defined(ANGELCLOUD_RESOURCE_VIEW)
CFLAGS+=	-DANGELCLOUD_RESOURCE_VIEW
.endif

.include <bsd.kmod.mk>
