package com.reallive.streamservice.stream.scheduler;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertInstanceOf;
import static org.junit.jupiter.api.Assertions.assertNotNull;
import static org.junit.jupiter.api.Assertions.assertNotSame;
import static org.junit.jupiter.api.Assertions.assertSame;
import static org.junit.jupiter.api.Assertions.assertTrue;

import com.reallive.streamservice.stream.MediaTestSupport;

import org.junit.jupiter.api.Test;
import org.springframework.beans.factory.annotation.Autowired;
import org.springframework.boot.test.context.SpringBootTest;
import org.springframework.context.ApplicationContext;
import org.springframework.scheduling.TaskScheduler;
import org.springframework.scheduling.annotation.Scheduled;
import org.springframework.scheduling.concurrent.ThreadPoolTaskScheduler;
import org.springframework.test.context.ActiveProfiles;
import org.springframework.test.context.DynamicPropertyRegistry;
import org.springframework.test.context.DynamicPropertySource;
import org.springframework.test.util.ReflectionTestUtils;

@SpringBootTest(
        properties = {
            "stream.reconciliation.enabled=true",
            "stream.reconciliation.scheduler-delay=1h",
            "stream.lifecycle.reconnect-sweep-enabled=true",
            "stream.lifecycle.reconnect-sweep-delay=1h"
        })
@ActiveProfiles("test")
class StreamMediaReconciliationEnabledContextTest {

    @DynamicPropertySource
    static void media(DynamicPropertyRegistry registry) {
        MediaTestSupport.register(registry);
    }

    @Autowired private ApplicationContext context;

    @Test
    void enablesReconciliationSchedulerWithDedicatedExecutorAlongsideReconnectScheduling()
            throws Exception {
        assertNotNull(context.getBean(StreamMediaReconciliationScheduler.class));
        assertNotNull(context.getBean(ReconnectExpirationScheduler.class));
        assertTrue(context.containsBean("reconciliationTaskScheduler"));

        TaskScheduler reconnectScheduler =
                context.getBean("reconnectTaskScheduler", TaskScheduler.class);
        TaskScheduler reconciliationScheduler =
                context.getBean("reconciliationTaskScheduler", TaskScheduler.class);
        assertSame(
                reconciliationScheduler,
                ReflectionTestUtils.getField(
                        context.getBean(StreamMediaReconciliationScheduler.class),
                        "reconciliationTaskScheduler"));
        assertNotSame(reconnectScheduler, reconciliationScheduler);

        ThreadPoolTaskScheduler reconnectPool =
                assertInstanceOf(ThreadPoolTaskScheduler.class, reconnectScheduler);
        ThreadPoolTaskScheduler reconciliationPool =
                assertInstanceOf(ThreadPoolTaskScheduler.class, reconciliationScheduler);
        assertEquals("reconnect-scheduler-", reconnectPool.getThreadNamePrefix());
        assertEquals("reconciliation-scheduler-", reconciliationPool.getThreadNamePrefix());
        assertEquals(1, reconnectPool.getScheduledThreadPoolExecutor().getCorePoolSize());
        assertEquals(1, reconciliationPool.getScheduledThreadPoolExecutor().getCorePoolSize());

        Scheduled reconciliationPass =
                StreamMediaReconciliationScheduler.class
                        .getDeclaredMethod("reconcileOnSchedule")
                        .getAnnotation(Scheduled.class);
        assertEquals("reconciliationTaskScheduler", reconciliationPass.scheduler());
    }
}
